package operatorfacade

import (
	"context"
	"fmt"
	"log"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

// fakeUsage 는 이동 전(호출 첫 회)·후 값을 돌려주는 metrics.k8s.io 대역이다.
type fakeUsage struct {
	nodeBefore, nodeAfter float64
	podBefore, podAfter   float64
	afterAt               time.Time // after 값의 관측 시각(Timestamp), Window 60s
	nodeErr, podErr       error
	nodeCalls, podCalls   int
}

func (f *fakeUsage) NodeUsage(_ context.Context, node string) (NodeUsage, error) {
	f.nodeCalls++
	if f.nodeErr != nil {
		return NodeUsage{}, f.nodeErr
	}
	if f.nodeCalls == 1 {
		return NodeUsage{CPUPercent: f.nodeBefore, Timestamp: time.Now().Add(-time.Minute), Window: time.Minute}, nil
	}
	return NodeUsage{CPUPercent: f.nodeAfter, Timestamp: f.afterAt, Window: time.Minute}, nil
}

func (f *fakeUsage) PodUsage(_ context.Context, ns, pod string) (PodUsage, error) {
	f.podCalls++
	if f.podErr != nil {
		return PodUsage{}, f.podErr
	}
	if f.podCalls == 1 {
		return PodUsage{CPUMilli: f.podBefore, Timestamp: time.Now().Add(-time.Minute), Window: time.Minute}, nil
	}
	return PodUsage{CPUMilli: f.podAfter, Timestamp: f.afterAt, Window: time.Minute}, nil
}

func cpuPlan() *types.ActionPlanV1 {
	p := testMigrationPlan()
	p.Parameters[paramTriggerResource] = "CPU"
	return p
}

func TestCPUTriggeredMoveJudgedOnSourceReliefAndProgress(t *testing.T) {
	cases := []struct {
		name          string
		usage         *fakeUsage
		want          string
		reasonContain string
	}{
		{"improved", &fakeUsage{nodeBefore: 90, nodeAfter: 40, podBefore: 1000, podAfter: 1500, afterAt: time.Now().Add(3 * time.Minute)}, "IMPROVED", "relieved"},
		{"degraded progress", &fakeUsage{nodeBefore: 90, nodeAfter: 40, podBefore: 1000, podAfter: 500, afterAt: time.Now().Add(3 * time.Minute)}, "DEGRADED", "progress fell"},
		{"no relief", &fakeUsage{nodeBefore: 90, nodeAfter: 85, podBefore: 1000, podAfter: 1000, afterAt: time.Now().Add(3 * time.Minute)}, "NO_EFFECT", "relief"},
		{"window not full after move", &fakeUsage{nodeBefore: 90, nodeAfter: 40, podBefore: 1000, podAfter: 1500, afterAt: time.Now()}, "UNKNOWN", "no full metrics window"},
		{"before unavailable", &fakeUsage{podErr: fmt.Errorf("pod metrics not found")}, "UNKNOWN", "unavailable before the move"},
	}
	for _, c := range cases {
		service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
		service.Usage = c.usage
		plan := cpuPlan()
		plan.IdempotencyKey = c.name
		result, err := service.Execute(context.Background(), plan)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if result.Effect.Classification != c.want || !strings.Contains(result.Effect.Reason, c.reasonContain) || result.Effect.Basis != effectBasisResourceRelief {
			t.Fatalf("%s: effect=%+v", c.name, result.Effect)
		}
		if c.want == "IMPROVED" && (result.Effect.SourceReliefPoints == nil || *result.Effect.SourceReliefPoints != 50) {
			t.Fatalf("%s: relief points %+v", c.name, result.Effect.SourceReliefPoints)
		}
	}
}

func TestGPUTriggeredMoveIsUnknownWithReason(t *testing.T) {
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
	plan := testMigrationPlan()
	plan.Parameters[paramTriggerResource] = "GPU"
	result, err := service.Execute(context.Background(), plan)
	if err != nil || result.Effect.Classification != "UNKNOWN" || !strings.Contains(result.Effect.Reason, "GPU") {
		t.Fatalf("effect=%+v err=%v", result.Effect, err)
	}
}

// before 는 같은 trace 의 다른 파드(Job 을 지켜보는 KFP 단계 파드, 0 B/s)가 아니라 원본 워크로드 파드다.
func TestIOJudgementMatchesWorkloadPodNotOtherTracePods(t *testing.T) {
	now := time.Now().UTC()
	poller := windowSnap("poller", "ml/training-op-driver", "node-source", now.Add(-10*time.Second), 0)
	repo := &listRepo{items: []*types.StorageSnapshotV1{
		windowSnap("before", "ml/pod-1", "node-source", now.Add(-time.Minute), 100),
		poller,
		windowSnap("other-after", "ml/someone-else", "node-target", now.Add(3*time.Minute), 1),
		windowSnap("after", "ml/pod-1-migrated", "node-target", now.Add(4*time.Minute), 150),
	}}
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
	service.Snapshots = repo
	plan := testMigrationPlan()
	plan.Parameters[paramTriggerResource] = "STORAGE_IO"
	result, err := service.Execute(context.Background(), plan)
	if err != nil || result.Effect.Classification != "IMPROVED" || *result.Effect.BeforeThroughputBPS != 200 || *result.Effect.AfterThroughputBPS != 300 {
		t.Fatalf("effect=%+v err=%v", result.Effect, err)
	}
}

func TestIOJudgementZeroBeforeIsUnknownWithSpecificReason(t *testing.T) {
	now := time.Now().UTC()
	repo := &listRepo{items: []*types.StorageSnapshotV1{
		windowSnap("before", "ml/pod-1", "node-source", now.Add(-time.Minute), 0),
		windowSnap("after", "ml/pod-1-migrated", "node-target", now.Add(4*time.Minute), 150),
	}}
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
	service.Snapshots = repo
	plan := testMigrationPlan()
	plan.Parameters[paramTriggerResource] = "STORAGE_IO"
	result, _ := service.Execute(context.Background(), plan)
	if result.Effect.Classification != "UNKNOWN" || !strings.Contains(result.Effect.Reason, "did no read/write") {
		t.Fatalf("effect=%+v", result.Effect)
	}
}

// --- 안티 진동·롤백 ---

type okReturn struct {
	ok     bool
	reason string
	calls  int
}

func (r *okReturn) CanReturn(context.Context, string, string, string, string) (bool, string) {
	r.calls++
	return r.ok, r.reason
}

func guardLoop(t *testing.T, usage *fakeUsage, runner *closedLoopRunner) MigrationClosedLoop {
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, runner)
	service.Results = NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())
	service.Usage = usage
	service.Deadline = time.Second // -race 에서도 첫 관측 전에 polling deadline 이 지나지 않게
	return service
}

func degradedUsage() *fakeUsage {
	return &fakeUsage{nodeBefore: 90, nodeAfter: 40, podBefore: 1000, podAfter: 300, afterAt: time.Now().Add(3 * time.Minute)}
}

func TestAntiOscillationMinDwellAndNoMoveBackKeyedOnTrace(t *testing.T) {
	runner := &closedLoopRunner{observation: MigrationObservation{Succeeded: true}}
	service := guardLoop(t, &fakeUsage{nodeBefore: 90, nodeAfter: 40, podBefore: 1000, podAfter: 1500, afterAt: time.Now().Add(3 * time.Minute)}, runner)
	first, err := service.Execute(context.Background(), cpuPlan())
	if err != nil || first.Status != types.ActionResultSucceeded || first.WorkloadKey != "trace:trace-1" || first.MovedFrom != "node-source" {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	// 이동된 파드(이름이 다름)를 곧바로 또 옮기려 하면 최소 체류에 걸린다.
	second := cpuPlan()
	second.ActionID, second.IdempotencyKey, second.Target.Name = "action-2", "k2", "pod-1-migrated"
	second.Parameters["source_node"], second.Target.NodeName = "node-target", "node-third"
	r2, err := service.Execute(context.Background(), second)
	if err != nil || r2.Status != types.ActionResultCooldown || !strings.Contains(strings.Join(r2.Evidence, " "), "min time on node") || runner.executeCalls != 1 {
		t.Fatalf("second=%+v calls=%d err=%v", r2, runner.executeCalls, err)
	}
	// 최소 체류가 지나도 되돌아가기 금지 구간 안이면 출발 노드로는 못 간다.
	service.MinDwell = time.Nanosecond
	back := cpuPlan()
	back.ActionID, back.IdempotencyKey, back.Target.Name = "action-3", "k3", "pod-1-migrated"
	back.Parameters["source_node"], back.Target.NodeName = "node-target", "node-source"
	r3, err := service.Execute(context.Background(), back)
	if err != nil || r3.Status != types.ActionResultCooldown || !strings.Contains(strings.Join(r3.Evidence, " "), "no move back") {
		t.Fatalf("back=%+v err=%v", r3, err)
	}
	// 다른 노드로는 허용
	r4plan := cpuPlan()
	r4plan.ActionID, r4plan.IdempotencyKey, r4plan.Target.Name = "action-4", "k4", "pod-1-migrated"
	r4plan.Parameters["source_node"], r4plan.Target.NodeName = "node-target", "node-third"
	r4plan.ContextRevision = first.ContextRevision // 실제 plan 은 현재 Context revision 을 싣는다
	service.Usage = &fakeUsage{nodeBefore: 90, nodeAfter: 40, podBefore: 1000, podAfter: 1500, afterAt: time.Now().Add(3 * time.Minute)}
	r4, err := service.Execute(context.Background(), r4plan)
	if err != nil || r4.Status != types.ActionResultSucceeded {
		t.Fatalf("r4=%+v err=%v", r4, err)
	}
}

func TestDegradedMoveQueuesOneReverseMigrationThenFreezes(t *testing.T) {
	runner := &closedLoopRunner{observation: MigrationObservation{Succeeded: true}}
	ret := &okReturn{ok: true}
	service := guardLoop(t, degradedUsage(), runner)
	service.RollbackEnabled, service.ReturnCheck = true, ret
	result, err := service.Execute(context.Background(), cpuPlan())
	if err != nil || result.Status != types.ActionResultRollbackPending || result.RollbackActionID == "" || result.FrozenUntil.IsZero() || ret.calls != 1 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	store := service.Results.(*ConfigMapActionResultStore)
	rbPlan, err := store.GetPlanByActionID(context.Background(), result.RollbackActionID)
	if err != nil || rbPlan.Target.Name != "pod-1-migrated" || rbPlan.Target.NodeName != "node-source" || stringParameter(rbPlan.Parameters, "source_node") != "node-target" || stringParameter(rbPlan.Parameters, "cause") != rollbackCause {
		t.Fatalf("rollback plan=%+v err=%v", rbPlan, err)
	}
	// worker 가 pending 롤백을 실행 → 원 Action 은 rolled_back + 동결
	service.Usage = &fakeUsage{nodeBefore: 40, nodeAfter: 40, podBefore: 300, podAfter: 300, afterAt: time.Now().Add(3 * time.Minute)}
	if err := (MigrationActionWorker{Loop: service}).ProcessOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	original, _ := store.GetResultByActionID(context.Background(), "action-1")
	if original.Status != types.ActionResultRolledBack || original.FrozenUntil.IsZero() {
		t.Fatalf("original after rollback=%+v", original)
	}
	rb, _ := store.GetResultByActionID(context.Background(), result.RollbackActionID)
	if rb.Status != types.ActionResultSucceeded || rb.RollbackOf != "action-1" || runner.executeCalls != 2 {
		t.Fatalf("rollback result=%+v calls=%d", rb, runner.executeCalls)
	}
	// 동결 중에는 같은 워크로드(trace)를 다시 옮기지 않는다
	again := cpuPlan()
	again.ActionID, again.IdempotencyKey, again.Target.Name, again.Target.NodeName = "action-9", "k9", "pod-1-migrated-migrated", "node-third"
	r, err := service.Execute(context.Background(), again)
	if err != nil || r.Status != types.ActionResultCooldown || !strings.Contains(strings.Join(r.Evidence, " "), "frozen") {
		t.Fatalf("frozen workload moved again: %+v err=%v", r, err)
	}
}

func TestDegradedMoveWithoutReturnCapacityIsRollbackFailed(t *testing.T) {
	runner := &closedLoopRunner{observation: MigrationObservation{Succeeded: true}}
	service := guardLoop(t, degradedUsage(), runner)
	service.RollbackEnabled, service.ReturnCheck = true, &okReturn{ok: false, reason: "source node lacks 2 cpu"}
	result, err := service.Execute(context.Background(), cpuPlan())
	if err != nil || result.Status != types.ActionResultRollbackFailed || !strings.Contains(strings.Join(result.Evidence, " "), "lacks 2 cpu") || runner.executeCalls != 1 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

// 역이동의 결과 줄은 "[P6] rollback result" 로 남겨, 같은 trace 의 원 이동 결과("[P6] migration result")와
// 하네스가 헷갈리지 않게 한다.
func TestRollbackResultIsLoggedSeparately(t *testing.T) {
	var buf strings.Builder
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	service := guardLoop(t, &fakeUsage{nodeBefore: 90, nodeAfter: 40, podBefore: 1000, podAfter: 1500, afterAt: time.Now().Add(3 * time.Minute)},
		&closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
	rb := cpuPlan()
	rb.ActionID, rb.IdempotencyKey = "migration-rb-x", "k-rb"
	rb.Parameters[paramRollbackOf] = "action-1"
	if _, err := service.Execute(context.Background(), rb); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, "[P6] rollback result rollback_of=action-1 status=succeeded") || strings.Contains(out, "[P6] migration result status=succeeded") {
		t.Fatalf("rollback result must be logged as '[P6] rollback result':\n%s", out)
	}
}

// v2.12.4: 동결·최소 체류·되돌아가기 금지는 워크로드(trace) 단위다 — 한 워크로드가 30 분 동결돼도
// 다른 과부하 노드의 다른 워크로드는 그 구간 안에 이동한다(클러스터 전체를 막지 않는다).
func TestFreezeIsPerWorkloadOtherNodeStillMigratesWithinWindow(t *testing.T) {
	runner := &closedLoopRunner{observation: MigrationObservation{Succeeded: true}}
	ret := &okReturn{ok: true}
	service := guardLoop(t, degradedUsage(), runner)
	service.RollbackEnabled, service.ReturnCheck = true, ret
	service.FreezeWindow = 30 * time.Minute
	a, err := service.Execute(context.Background(), cpuPlan()) // 워크로드 A: node-source → node-target, DEGRADED
	if err != nil || a.Status != types.ActionResultRollbackPending || a.FrozenUntil.Before(time.Now().Add(29*time.Minute)) {
		t.Fatalf("workload A: %+v err=%v", a, err)
	}
	service.Usage = &fakeUsage{nodeBefore: 40, nodeAfter: 40, podBefore: 300, podAfter: 300, afterAt: time.Now().Add(3 * time.Minute)}
	if err := (MigrationActionWorker{Loop: service}).ProcessOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 워크로드 B 는 자기 trace 의 Context 를 가진다(다른 학습 실행).
	base, err := service.ContextStore.Get(context.Background(), "context-1")
	if err != nil {
		t.Fatal(err)
	}
	envB := *base
	envB.ContextID, envB.TraceID, envB.Revision = "context-2", "trace-2", 0
	cur, err := service.ContextStore.Put(context.Background(), &envB, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 워크로드 B: 다른 과부하 노드(node-other)의 다른 파드·trace — A 의 동결 구간 안
	b := cpuPlan()
	b.ActionID, b.IdempotencyKey, b.TraceID, b.ContextID, b.Target.Name = "action-b", "kb", "trace-2", "context-2", "pod-2"
	b.Parameters["source_node"], b.Target.NodeName = "node-other", "node-target"
	b.ContextRevision = cur.Revision
	service.Usage = &fakeUsage{nodeBefore: 95, nodeAfter: 30, podBefore: 1000, podAfter: 1500, afterAt: time.Now().Add(3 * time.Minute)}
	rB, err := service.Execute(context.Background(), b)
	if err != nil || rB.Status != types.ActionResultSucceeded || rB.WorkloadKey != "trace:trace-2" || rB.MovedFrom != "node-other" {
		t.Fatalf("workload B on another node was blocked by A's freeze: %+v err=%v", rB, err)
	}
	// A 는 여전히 동결
	again := cpuPlan()
	again.ActionID, again.IdempotencyKey, again.Target.Name, again.Target.NodeName = "action-a2", "ka2", "pod-1-migrated-migrated", "node-third"
	rA, err := service.Execute(context.Background(), again)
	if err != nil || rA.Status != types.ActionResultCooldown || !strings.Contains(strings.Join(rA.Evidence, " "), "frozen") {
		t.Fatalf("workload A not frozen: %+v err=%v", rA, err)
	}
	if runner.executeCalls != 3 { // A, A 롤백, B
		t.Fatalf("executeCalls=%d, want 3", runner.executeCalls)
	}
}
