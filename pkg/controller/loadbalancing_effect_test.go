package controller

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// lbK8s 는 loadbalancing 이 읽는 노드 상태만 채운 K8s 대역이다(나머지는 MockK8sClient stub).
type lbK8s struct {
	*MockK8sClient
	cpu, mem map[string]int32
	gpu      map[string]int32 // 측정된 GPU 사용률(없으면 미측정)
	gpuCap   map[string]int32
	storage  map[string][3]int64 // read, write, iops (없으면 미측정)
	pods     map[string][]types.PodRef
}

func (k *lbK8s) ListNodes(ctx context.Context) ([]string, error) {
	out := make([]string, 0, len(k.cpu))
	for _, n := range []string{"w1", "w2", "w3"} {
		if _, ok := k.cpu[n]; ok {
			out = append(out, n)
		}
	}
	return out, nil
}
func (k *lbK8s) GetNodeMetrics(ctx context.Context, n string) (int32, int32, error) {
	return k.cpu[n], k.mem[n], nil
}
func (k *lbK8s) GetNodeCapacity(ctx context.Context, n string) (string, string, int32, error) {
	return "8", "32Gi", k.gpuCap[n], nil
}
func (k *lbK8s) GetNodePodCount(ctx context.Context, n string) (int32, error) {
	return int32(len(k.pods[n])), nil
}
func (k *lbK8s) GetNodeGPUUtilization(ctx context.Context, n string) (int32, error) {
	if v, ok := k.gpu[n]; ok {
		return v, nil
	}
	return 0, fmt.Errorf("dcgm: no gpu metrics for %s", n)
}
func (k *lbK8s) GetNodeStorageMetrics(ctx context.Context, n string) (int64, int64, int64, int32, error) {
	if v, ok := k.storage[n]; ok {
		return v[0], v[1], v[2], 0, nil
	}
	return 0, 0, 0, 0, fmt.Errorf("node storage metrics unavailable for %s", n)
}
func (k *lbK8s) ListPodsOnNode(ctx context.Context, n string) ([]types.PodRef, error) {
	return k.pods[n], nil
}

type fakeMoves struct {
	mu       sync.Mutex
	movable  map[string][]MovablePod
	outcome  LoadbalanceMoveOutcome
	executed []LoadbalanceMove
}

func (f *fakeMoves) MovablePods(ctx context.Context, node, ns string) ([]MovablePod, map[string]string) {
	return f.movable[node], map[string]string{"ml/sys": "no trace-id annotation"}
}

func (f *fakeMoves) ExecuteMove(ctx context.Context, m LoadbalanceMove) LoadbalanceMoveOutcome {
	f.mu.Lock()
	f.executed = append(f.executed, m)
	f.mu.Unlock()
	return f.outcome
}

type fakeLBJudge struct {
	mu      sync.Mutex
	nodes   []string
	actedAt time.Time
	judged  bool
}

func (f *fakeLBJudge) CaptureLoadbalanceBefore(ctx context.Context, nodes []string) types.OperatorEffectSample {
	f.mu.Lock()
	f.nodes = append([]string(nil), nodes...)
	f.mu.Unlock()
	v := 65.0
	return types.OperatorEffectSample{Value: &v, Unit: "cpu_util_spread_points"}
}

func (f *fakeLBJudge) JudgeLoadbalance(ctx context.Context, before types.OperatorEffectSample, actedAt time.Time) types.OperatorEffectV1 {
	f.mu.Lock()
	f.actedAt, f.judged = actedAt, true
	f.mu.Unlock()
	a := 15.0
	now := time.Now()
	return types.OperatorEffectV1{Operator: "loadbalance", Effect: types.EffectImproved, Basis: "node_cpu_util_spread_points",
		Before: &before, After: &types.OperatorEffectSample{Value: &a}, Verification: types.VerificationVerified,
		Reason: "node_cpu_util_spread_points 65.0 -> 15.0", JudgedAt: &now}
}

func spreadReq() *types.LoadbalancingRequest {
	return &types.LoadbalancingRequest{Strategy: "load_spreading", TargetNodes: []string{"w1", "w2"}, ImbalanceMinPoints: 20,
		TriggerResource: "CPU", Namespace: "ml"}
}

func waitLB(t *testing.T, lc *LoadbalancingController, id string) *types.LoadbalancingResponse {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := lc.GetLoadbalancingJob(id)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Status == types.LoadbalancingStatusCompleted || resp.Status == types.LoadbalancingStatusFailed {
			return resp
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("loadbalancing %s did not finish", id)
	return nil
}

func TestLoadbalanceMoveGoesThroughClosedLoopAndEffectIsJudged(t *testing.T) {
	buf := captureLog(t)
	k := &lbK8s{MockK8sClient: new(MockK8sClient), cpu: map[string]int32{"w1": 85, "w2": 20}, mem: map[string]int32{"w1": 40, "w2": 40}}
	finished := time.Now().Add(-time.Second)
	// w1 85% / w2 20% of 8 cores: moving busy(2400m) -> 55% / 50% (spread 5), idle(100m) -> 83.75 / 21.25 (62.5).
	moves := &fakeMoves{movable: map[string][]MovablePod{"w1": {{Namespace: "ml", Name: "idle", CPUMilli: f64(100)}, {Namespace: "ml", Name: "busy", CPUMilli: f64(2400)}}},
		outcome: LoadbalanceMoveOutcome{ActionID: "migration-lb-1", Status: "succeeded", Succeeded: true, Moved: true, TraceID: "tr-9", FinishedAt: finished}}
	judge := &fakeLBJudge{}
	// migrationController 가 nil 이면 직접 StartMigration 호출은 panic 한다 — 이동은 closed loop 로만 가야 한다.
	lc := NewLoadbalancingController(k, nil)
	lc.SetMoveExecutor(moves)
	lc.SetEffectJudge(judge)
	id, err := lc.StartLoadbalancing(spreadReq())
	if err != nil {
		t.Fatal(err)
	}
	resp := waitLB(t, lc, id)
	d := resp.Details
	if resp.Status != types.LoadbalancingStatusCompleted || d.SuccessfulMigrations != 1 || len(moves.executed) != 1 {
		t.Fatalf("status=%s details=%+v executed=%d", resp.Status, d, len(moves.executed))
	}
	if got := moves.executed[0].Plan; got.PodName != "busy" || got.SourceNode != "w1" || got.TargetNode != "w2" {
		t.Fatalf("move = %+v, want busy w1->w2 (the measured move that reduces the spread most, max->min node)", got)
	}
	if d.ExecutedMigrations[0].ActionID != "migration-lb-1" || d.ExecutedMigrations[0].Status != "success" {
		t.Fatalf("executed = %+v", d.ExecutedMigrations[0])
	}
	if d.EffectState != types.EffectStateJudged || d.Effect == nil || d.Effect.Effect != types.EffectImproved {
		t.Fatalf("effect_state=%s effect=%+v", d.EffectState, d.Effect)
	}
	if strings.Join(judge.nodes, ",") != "w1,w2" || !judge.actedAt.Equal(finished) {
		t.Fatalf("judge nodes=%v actedAt=%s want w1,w2 at %s (after the last finished move)", judge.nodes, judge.actedAt, finished)
	}
	if d.ResourceImprovement != nil {
		t.Fatalf("immediate re-read 'improvement' must not be reported: %+v", d.ResourceImprovement)
	}
	line := buf.String()
	if !strings.Contains(line, "trace_id=tr-9 [P6] loadbalance result status=succeeded effect=IMPROVED basis=node_cpu_util_spread_points before=65.0 after=15.0 verification=verified") ||
		!strings.Contains(line, "loadbalancing="+id) || !strings.Contains(line, "moves_succeeded=1") {
		t.Fatalf("no [P6] loadbalance line:\n%s", line)
	}
}

func TestLoadbalanceCooldownMoveIsNotASuccessAndNotJudged(t *testing.T) {
	buf := captureLog(t)
	k := &lbK8s{MockK8sClient: new(MockK8sClient), cpu: map[string]int32{"w1": 85, "w2": 20}, mem: map[string]int32{"w1": 40, "w2": 40}}
	moves := &fakeMoves{movable: map[string][]MovablePod{"w1": {{Namespace: "ml", Name: "busy", CPUMilli: f64(2400)}}},
		outcome: LoadbalanceMoveOutcome{ActionID: "migration-lb-1", Status: "cooldown", Reason: "anti-oscillation: moved 2m ago"}}
	judge := &fakeLBJudge{}
	lc := NewLoadbalancingController(k, nil)
	lc.SetMoveExecutor(moves)
	lc.SetEffectJudge(judge)
	id, _ := lc.StartLoadbalancing(spreadReq())
	d := waitLB(t, lc, id).Details
	if d.SuccessfulMigrations != 0 || d.SkippedMigrations != 1 || d.ExecutedMigrations[0].Status != "skipped" {
		t.Fatalf("details = %+v", d)
	}
	if d.EffectState != types.EffectStateNoneRecorded || judge.judged {
		t.Fatalf("effect_state=%s judged=%v", d.EffectState, judge.judged)
	}
	if !strings.Contains(buf.String(), "[P6] loadbalance result status=no_move effect=UNKNOWN") || !strings.Contains(buf.String(), "anti-oscillation") {
		t.Fatalf("log:\n%s", buf.String())
	}
}

func TestLoadbalanceWithoutClosedLoopNeverMovesDirectly(t *testing.T) {
	// legacy load_spreading (w1 avg 90% > 80, w2 avg 20% < 50) plans a move; without the closed loop it must be skipped.
	k := &lbK8s{MockK8sClient: new(MockK8sClient), cpu: map[string]int32{"w1": 90, "w2": 20}, mem: map[string]int32{"w1": 90, "w2": 20},
		pods: map[string][]types.PodRef{"w1": {{Name: "busy", Namespace: "ml"}}}}
	lc := NewLoadbalancingController(k, nil)
	id, _ := lc.StartLoadbalancing(&types.LoadbalancingRequest{Strategy: "load_spreading", Namespace: "ml"})
	d := waitLB(t, lc, id).Details
	if len(d.ExecutedMigrations) != 1 || d.ExecutedMigrations[0].Status != "skipped" ||
		!strings.Contains(d.ExecutedMigrations[0].ErrorMessage, "closed loop") || d.SuccessfulMigrations != 0 {
		t.Fatalf("details = %+v", d)
	}
}

func TestLoadbalanceSpreadBelowMinimumMakesNoPlan(t *testing.T) {
	k := &lbK8s{MockK8sClient: new(MockK8sClient), cpu: map[string]int32{"w1": 50, "w2": 40}, mem: map[string]int32{"w1": 40, "w2": 40}}
	moves := &fakeMoves{movable: map[string][]MovablePod{"w1": {{Namespace: "ml", Name: "busy"}}}}
	lc := NewLoadbalancingController(k, nil)
	lc.SetMoveExecutor(moves)
	id, _ := lc.StartLoadbalancing(spreadReq())
	d := waitLB(t, lc, id).Details
	if len(d.PlannedMigrations) != 0 || len(moves.executed) != 0 || !strings.Contains(d.PlanReason, "10.0 < 20.0") ||
		d.EffectState != types.EffectStateNoneRecorded {
		t.Fatalf("details = %+v", d)
	}
}

func TestLoadbalanceThresholdDefaultsAreConfigurationRecordedInStatus(t *testing.T) {
	t.Setenv("LOADBALANCE_UNDERLOAD_THRESHOLD", "30")
	k := &lbK8s{MockK8sClient: new(MockK8sClient), cpu: map[string]int32{"w1": 90, "w2": 45}, mem: map[string]int32{"w1": 90, "w2": 45}}
	lc := NewLoadbalancingController(k, nil)
	id, _ := lc.StartLoadbalancing(&types.LoadbalancingRequest{Strategy: "load_spreading"})
	d := waitLB(t, lc, id).Details
	for key, want := range map[string]string{"cpu_threshold": "80", "underload_threshold": "30", "storage_read_threshold": "500",
		"storage_write_threshold": "200", "storage_iops_threshold": "5000", "max_migrations_per_cycle": "5"} {
		if !strings.HasPrefix(d.ConfigDefaults[key], want) {
			t.Fatalf("config_defaults[%s] = %q, want %s...", key, d.ConfigDefaults[key], want)
		}
	}
	// w2 평균 45% 는 설정 underload 30% 보다 높아 underloaded 가 아니다 → 계획 없음(이전 고정 50% 였다면 이동 계획).
	if len(d.PlannedMigrations) != 0 {
		t.Fatalf("planned = %+v, want none (underload threshold 30 from configuration)", d.PlannedMigrations)
	}
}

func TestBalanceScoreExcludesUnmeasuredGPUAndStorage(t *testing.T) {
	k := &lbK8s{MockK8sClient: new(MockK8sClient), cpu: map[string]int32{"w1": 50, "w2": 50}, mem: map[string]int32{"w1": 40, "w2": 40},
		gpuCap: map[string]int32{"w1": 1, "w2": 1}, gpu: map[string]int32{"w1": 90}}
	lc := NewLoadbalancingController(k, nil)
	state, err := lc.analyzeClusterState(&LoadbalancingJob{Request: &types.LoadbalancingRequest{}})
	if err != nil {
		t.Fatal(err)
	}
	if state.BalanceScore != 100 {
		t.Fatalf("balance score = %.1f, want 100 (unmeasured GPU on w2 must not count as 0%%)", state.BalanceScore)
	}
	if !strings.Contains(state.BalanceScoreBasis, "gpu") || !strings.Contains(state.BalanceScoreBasis, "storage") {
		t.Fatalf("basis = %q, want gpu/storage named as excluded", state.BalanceScoreBasis)
	}
	for _, n := range state.Nodes {
		if n.NodeName == "w2" && n.GPUMeasured {
			t.Fatalf("w2 gpu reported as measured")
		}
	}
}

func f64(v float64) *float64 { return &v }

func TestLoadbalanceSpreadModeWithoutClosedLoopPlansNothing(t *testing.T) {
	k := &lbK8s{MockK8sClient: new(MockK8sClient), cpu: map[string]int32{"w1": 85, "w2": 20}, mem: map[string]int32{"w1": 40, "w2": 40}}
	lc := NewLoadbalancingController(k, nil)
	id, _ := lc.StartLoadbalancing(spreadReq())
	d := waitLB(t, lc, id).Details
	if len(d.PlannedMigrations) != 0 || !strings.Contains(d.PlanReason, "closed loop is not configured") {
		t.Fatalf("details = %+v", d)
	}
}

func TestLoadbalanceSpreadPlanRefusesAMoveThatFlipsTheImbalance(t *testing.T) {
	k := &lbK8s{MockK8sClient: new(MockK8sClient), cpu: map[string]int32{"w1": 85, "w2": 20}, mem: map[string]int32{"w1": 40, "w2": 40}}
	// huge(6000m): 85-75=10% / 20+75=95% -> spread 85 > 65: the move would only flip the imbalance.
	moves := &fakeMoves{movable: map[string][]MovablePod{"w1": {{Namespace: "ml", Name: "huge", CPUMilli: f64(6000)}, {Namespace: "ml", Name: "nometrics"}}}}
	lc := NewLoadbalancingController(k, nil)
	lc.SetMoveExecutor(moves)
	id, _ := lc.StartLoadbalancing(spreadReq())
	d := waitLB(t, lc, id).Details
	if len(d.PlannedMigrations) != 0 || len(moves.executed) != 0 || !strings.Contains(d.PlanReason, "no single measured move reduces") ||
		!strings.Contains(d.PlanReason, "nometrics") {
		t.Fatalf("details = %+v", d)
	}
}
