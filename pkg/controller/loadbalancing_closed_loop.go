package controller

// v2.13 item 7: loadbalance operator — 측정 기반 계획, migration closed loop 를 통한 이동, 효과 판정.
//
// 이동: 각 이동은 LoadbalanceMoveExecutor(operatorfacade.LoadbalanceMoves)가 migration ActionPlan 으로 접수해
// MigrationClosedLoop(cooldown·워크로드 안티 진동·P3·P6)으로 실행하고 끝날 때까지 지켜본다. succeeded 일 때만
// 성공으로 센다(접수는 성공이 아니다). executor 가 없으면(MIGRATION_CLOSED_LOOP_ENABLED 꺼짐) 이동하지 않는다 —
// loadbalance 가 cooldown/안티 진동을 우회해 MigrationController 를 직접 부르지 않는다.
//
// 효과: before = 후보 노드의 실측 CPU 사용률 편차(최고-최저, %p), after = 마지막 이동이 끝난 뒤 전체 구간의
// 같은 노드 편차. 낮을수록 좋다. GET details.effect_state / details.effect 와 [P6] loadbalance 줄.

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"

	"k8s.io/apimachinery/pkg/api/resource"
)

// MovablePod 는 closed loop 로 옮길 수 있는 파드다. CPUMilli 는 실측(metrics.k8s.io), 없으면 nil.
type MovablePod struct {
	Namespace string
	Name      string
	CPUMilli  *float64
}

// LoadbalanceMove 는 loadbalance 가 결정한 이동 한 건이다.
type LoadbalanceMove struct {
	JobID           string
	Cycle           int
	Plan            types.MigrationPlan
	TriggerResource string
}

// LoadbalanceMoveOutcome 은 closed loop 이동 한 건의 최종 결과다.
type LoadbalanceMoveOutcome struct {
	ActionID string
	// Status 는 ActionResult 최종 상태(succeeded, cooldown, failed, timed_out, ...) 또는 skipped(접수 전 부적합).
	Status string
	// Succeeded 는 migration 이 끝까지 성공했는지(ActionResult succeeded)다.
	Succeeded bool
	// Moved 는 파드가 실제로 대상 노드로 옮겨져 남아 있는지(롤백되지 않음)다. 효과 구간 기준 시각에 쓴다.
	Moved      bool
	Reason     string
	TraceID    string
	FinishedAt time.Time
	// v2.13 bundle 1: 롤백용 — 옮긴 파드(원래 이름)와 실제 출발/도착 노드. 실행기가 비워 두면 계획 값으로 채운다.
	Namespace, PodName string
	From, To           string
}

// fillMove 는 실행기가 채우지 않은 파드·노드를 계획 값으로 채운다.
func (o *LoadbalanceMoveOutcome) fillMove(p types.MigrationPlan) {
	if o.Namespace == "" {
		o.Namespace = p.PodNamespace
	}
	if o.PodName == "" {
		o.PodName = p.PodName
	}
	if o.From == "" {
		o.From = p.SourceNode
	}
	if o.To == "" {
		o.To = p.TargetNode
	}
}

// LoadbalanceRollback 은 DEGRADED 뒤 옮긴 파드 하나를 출발 노드로 되돌리는 이동이다.
// OriginalActionID 는 원 이동 ActionPlan id 이며, 롤백 plan 은 rollback_of=<원 id>, cause=rollback 으로 접수돼
// migration 롤백과 같이 안티 진동 규칙에서 제외되고 끝나면 원 이동 결과가 rolled_back/rollback_failed 로 바뀐다.
type LoadbalanceRollback struct {
	JobID            string
	OriginalActionID string
	TraceID          string
	Namespace        string
	// PodName 은 옮기기 전 파드 이름이다(옮긴 파드는 이름이 바뀌므로 실행기가 trace 와 From 노드로 찾는다).
	PodName string
	// From 은 지금 파드가 있는 노드(원 이동의 도착), To 는 되돌아갈 노드(원 이동의 출발)다.
	From, To string
}

// LoadbalanceRollbackExecutor 는 롤백 이동을 migration closed loop 로 실행한다(operatorfacade.LoadbalanceMoves).
// LoadbalanceMoveExecutor 가 이것도 구현해야 롤백할 수 있다.
type LoadbalanceRollbackExecutor interface {
	// RollbackMove 는 롤백 ActionPlan 을 접수하고 최종 상태까지 기다린다(블로킹).
	RollbackMove(ctx context.Context, rb LoadbalanceRollback) LoadbalanceMoveOutcome
}

// SetRollbackEnabled 는 DEGRADED 판정 뒤 롤백 스위치다(LOADBALANCE_ROLLBACK_ENABLED).
func (lc *LoadbalancingController) SetRollbackEnabled(on bool) {
	lc.jobsMux.Lock()
	lc.rollbackEnabled = on
	lc.jobsMux.Unlock()
}

// LoadbalanceMoveExecutor 는 이동을 migration closed loop 로 실행한다(operatorfacade.LoadbalanceMoves).
type LoadbalanceMoveExecutor interface {
	// MovablePods 는 노드의 closed loop 이동 가능 파드(실측 CPU 내림차순)와 제외 파드("ns/name" -> 사유)다.
	MovablePods(ctx context.Context, node, namespace string) ([]MovablePod, map[string]string)
	// ExecuteMove 는 ActionPlan 을 접수하고 최종 상태까지 기다린다(블로킹).
	ExecuteMove(ctx context.Context, move LoadbalanceMove) LoadbalanceMoveOutcome
}

// LoadbalanceEffectJudge 는 노드 CPU 사용률 편차의 전후를 실측으로 판정한다(operatorfacade.LoadbalanceEffect).
type LoadbalanceEffectJudge interface {
	CaptureLoadbalanceBefore(ctx context.Context, nodes []string) types.OperatorEffectSample
	// JudgeLoadbalance 는 actedAt(마지막 이동 완료) 뒤 전체 after 구간을 기다려 판정한다(블로킹).
	JudgeLoadbalance(ctx context.Context, before types.OperatorEffectSample, actedAt time.Time) types.OperatorEffectV1
}

// SetMoveExecutor 는 closed loop 이동 실행기를 연결한다.
func (lc *LoadbalancingController) SetMoveExecutor(e LoadbalanceMoveExecutor) {
	lc.jobsMux.Lock()
	lc.moves = e
	lc.jobsMux.Unlock()
}

// SetEffectJudge 는 효과 판정기를 연결한다.
func (lc *LoadbalancingController) SetEffectJudge(j LoadbalanceEffectJudge) {
	lc.jobsMux.Lock()
	lc.effectJudge = j
	lc.jobsMux.Unlock()
}

func (lc *LoadbalancingController) deps() (LoadbalanceMoveExecutor, LoadbalanceEffectJudge) {
	lc.jobsMux.RLock()
	defer lc.jobsMux.RUnlock()
	return lc.moves, lc.effectJudge
}

// LoadbalanceDefaults 는 요청에 값이 없을 때 쓰는 설정 기본값이다(측정값 아님). env 로 바꿀 수 있다:
//
//	LOADBALANCE_CPU_THRESHOLD=80 LOADBALANCE_MEMORY_THRESHOLD=80 LOADBALANCE_GPU_THRESHOLD=80   (과부하 %, legacy 전략)
//	LOADBALANCE_UNDERLOAD_THRESHOLD=50                                                         (여유 노드 평균 % 상한)
//	LOADBALANCE_STORAGE_READ_THRESHOLD=500 (MB/s) LOADBALANCE_STORAGE_WRITE_THRESHOLD=200 (MB/s)
//	LOADBALANCE_STORAGE_IOPS_THRESHOLD=5000 LOADBALANCE_MAX_MIGRATIONS_PER_CYCLE=5
//	LOADBALANCE_WEIGHTED_OVERLOAD_SCORE=0.8 LOADBALANCE_WEIGHTED_UNDERLOAD_SCORE=0.4             (storage_aware_weighted)
//	LOADBALANCE_POD_COUNT_THRESHOLD_RATIO=0.5                                                  (pod_count, 클러스터 전체)
type LoadbalanceDefaults struct {
	CPUThreshold, MemoryThreshold, GPUThreshold, UnderloadThreshold int32
	StorageRead, StorageWrite, StorageIOPS                          int64
	MaxMigrationsPerCycle                                           int32
	WeightedOverload, WeightedUnderload, PodCountThresholdRatio     float64
}

func envInt(getenv func(string) string, key string, def int64) int64 {
	if v, err := strconv.ParseInt(strings.TrimSpace(getenv(key)), 10, 64); err == nil && v > 0 {
		return v
	}
	return def
}

func envFloat(getenv func(string) string, key string, def float64) float64 {
	if v, err := strconv.ParseFloat(strings.TrimSpace(getenv(key)), 64); err == nil && v > 0 {
		return v
	}
	return def
}

// LoadLoadbalanceDefaults 는 env(없으면 문서화된 기본값)로 설정 기본값을 읽는다.
func LoadLoadbalanceDefaults(getenv func(string) string) LoadbalanceDefaults {
	if getenv == nil {
		getenv = os.Getenv
	}
	return LoadbalanceDefaults{
		CPUThreshold:           int32(envInt(getenv, "LOADBALANCE_CPU_THRESHOLD", 80)),
		MemoryThreshold:        int32(envInt(getenv, "LOADBALANCE_MEMORY_THRESHOLD", 80)),
		GPUThreshold:           int32(envInt(getenv, "LOADBALANCE_GPU_THRESHOLD", 80)),
		UnderloadThreshold:     int32(envInt(getenv, "LOADBALANCE_UNDERLOAD_THRESHOLD", 50)),
		StorageRead:            envInt(getenv, "LOADBALANCE_STORAGE_READ_THRESHOLD", 500),
		StorageWrite:           envInt(getenv, "LOADBALANCE_STORAGE_WRITE_THRESHOLD", 200),
		StorageIOPS:            envInt(getenv, "LOADBALANCE_STORAGE_IOPS_THRESHOLD", 5000),
		MaxMigrationsPerCycle:  int32(envInt(getenv, "LOADBALANCE_MAX_MIGRATIONS_PER_CYCLE", 5)),
		WeightedOverload:       envFloat(getenv, "LOADBALANCE_WEIGHTED_OVERLOAD_SCORE", 0.8),
		WeightedUnderload:      envFloat(getenv, "LOADBALANCE_WEIGHTED_UNDERLOAD_SCORE", 0.4),
		PodCountThresholdRatio: envFloat(getenv, "LOADBALANCE_POD_COUNT_THRESHOLD_RATIO", 0.5),
	}
}

// applyDefaults 는 비어 있는 요청 임계값을 설정 기본값으로 채우고, 채운 항목(key -> "값 (출처)")을 돌려준다.
func (d LoadbalanceDefaults) applyDefaults(req *types.LoadbalancingRequest) map[string]string {
	out := map[string]string{}
	set32 := func(key, env string, v *int32, def int32) {
		if *v == 0 {
			*v = def
			out[key] = fmt.Sprintf("%d (configuration default, env %s)", def, env)
		}
	}
	set64 := func(key, env string, v *int64, def int64) {
		if *v == 0 {
			*v = def
			out[key] = fmt.Sprintf("%d (configuration default, env %s)", def, env)
		}
	}
	set32("cpu_threshold", "LOADBALANCE_CPU_THRESHOLD", &req.CPUThreshold, d.CPUThreshold)
	set32("memory_threshold", "LOADBALANCE_MEMORY_THRESHOLD", &req.MemoryThreshold, d.MemoryThreshold)
	set32("gpu_threshold", "LOADBALANCE_GPU_THRESHOLD", &req.GPUThreshold, d.GPUThreshold)
	set32("underload_threshold", "LOADBALANCE_UNDERLOAD_THRESHOLD", &req.UnderloadThreshold, d.UnderloadThreshold)
	set32("max_migrations_per_cycle", "LOADBALANCE_MAX_MIGRATIONS_PER_CYCLE", &req.MaxMigrationsPerCycle, d.MaxMigrationsPerCycle)
	set64("storage_read_threshold", "LOADBALANCE_STORAGE_READ_THRESHOLD", &req.StorageReadThreshold, d.StorageRead)
	set64("storage_write_threshold", "LOADBALANCE_STORAGE_WRITE_THRESHOLD", &req.StorageWriteThreshold, d.StorageWrite)
	set64("storage_iops_threshold", "LOADBALANCE_STORAGE_IOPS_THRESHOLD", &req.StorageIOPSThreshold, d.StorageIOPS)
	// 요청 필드가 없는 비율 임계값도 설정임을 남긴다.
	out["weighted_overload_score"] = fmt.Sprintf("%.2f (configuration, env LOADBALANCE_WEIGHTED_OVERLOAD_SCORE)", d.WeightedOverload)
	out["weighted_underload_score"] = fmt.Sprintf("%.2f (configuration, env LOADBALANCE_WEIGHTED_UNDERLOAD_SCORE)", d.WeightedUnderload)
	out["pod_count_threshold_ratio"] = fmt.Sprintf("%.2f (configuration, env LOADBALANCE_POD_COUNT_THRESHOLD_RATIO)", d.PodCountThresholdRatio)
	return out
}

// candidatePods 는 계획에 쓸 노드의 파드다. closed loop 실행기가 있으면 이동 가능 파드(실측 CPU 순)만,
// 없으면 노드 파드 목록(이동은 어차피 skipped 로 남는다).
func (lc *LoadbalancingController) candidatePods(ctx context.Context, node, namespace string) []types.PodRef {
	moves, _ := lc.deps()
	if moves != nil {
		pods, _ := moves.MovablePods(ctx, node, namespace)
		out := make([]types.PodRef, 0, len(pods))
		for _, p := range pods {
			out = append(out, types.PodRef{Name: p.Name, Namespace: p.Namespace})
		}
		return out
	}
	pods, err := lc.k8sClient.ListPodsOnNode(ctx, node)
	if err != nil {
		return nil
	}
	out := make([]types.PodRef, 0, len(pods))
	for _, p := range pods {
		if namespace == "" || p.Namespace == namespace {
			out = append(out, p)
		}
	}
	return out
}

// calculateSpreadPlan 은 측정 편차 모드(ImbalanceMinPoints>0)의 계획이다: 후보 노드 중 실측 CPU 최고 노드의 이동 가능
// 파드 중, 실측 CPU 사용량(milli)을 최저 노드로 옮겼을 때 후보 노드 편차가 가장 작아지는 파드 한 개(편차가 줄어드는
// 경우만 — 불균형을 뒤집기만 하는 이동은 하지 않는다). 파드 CPU 가 측정되지 않았거나 노드 allocatable 을 모르면
// 그 파드는 평가할 수 없어 제외하고 사유에 남긴다.
func (lc *LoadbalancingController) calculateSpreadPlan(job *LoadbalancingJob, state *types.ClusterState) ([]types.MigrationPlan, string) {
	if len(state.Nodes) < 2 {
		return nil, fmt.Sprintf("measured spread needs at least 2 candidate nodes with CPU metrics (have %d)", len(state.Nodes))
	}
	hi, lo := state.Nodes[0], state.Nodes[0]
	for _, n := range state.Nodes[1:] {
		if n.CPUPercent > hi.CPUPercent {
			hi = n
		}
		if n.CPUPercent < lo.CPUPercent {
			lo = n
		}
	}
	spread := float64(hi.CPUPercent - lo.CPUPercent)
	min := job.Request.ImbalanceMinPoints
	if spread < min {
		return nil, fmt.Sprintf("measured node CPU spread %.1f < %.1f points (%s %d%%, %s %d%%); no move", spread, min,
			hi.NodeName, hi.CPUPercent, lo.NodeName, lo.CPUPercent)
	}
	head := fmt.Sprintf("measured node CPU spread %.1f >= %.1f points (%s %d%% -> %s %d%%)", spread, min, hi.NodeName, hi.CPUPercent, lo.NodeName, lo.CPUPercent)
	moves, _ := lc.deps()
	if moves == nil {
		return nil, head + "; migration closed loop is not configured, no movable pods"
	}
	pods, skipped := moves.MovablePods(context.Background(), hi.NodeName, job.Request.Namespace)
	hiAlloc, errHi := resource.ParseQuantity(hi.CPUCapacity)
	loAlloc, errLo := resource.ParseQuantity(lo.CPUCapacity)
	if errHi != nil || errLo != nil || hiAlloc.MilliValue() <= 0 || loAlloc.MilliValue() <= 0 {
		return nil, head + fmt.Sprintf("; node allocatable cpu unknown (%s=%q, %s=%q), move effect cannot be evaluated", hi.NodeName, hi.CPUCapacity, lo.NodeName, lo.CPUCapacity)
	}
	var notes []string
	for k, v := range skipped {
		notes = append(notes, k+": "+v)
	}
	best, bestSpread := -1, spread
	for i, p := range pods {
		if p.CPUMilli == nil {
			notes = append(notes, p.Namespace+"/"+p.Name+": pod CPU not measured")
			continue
		}
		hiAfter := float64(hi.CPUPercent) - *p.CPUMilli/float64(hiAlloc.MilliValue())*100
		loAfter := float64(lo.CPUPercent) + *p.CPUMilli/float64(loAlloc.MilliValue())*100
		maxV, minV := math.Max(hiAfter, loAfter), math.Min(hiAfter, loAfter)
		for _, n := range state.Nodes {
			if n.NodeName == hi.NodeName || n.NodeName == lo.NodeName {
				continue
			}
			maxV, minV = math.Max(maxV, float64(n.CPUPercent)), math.Min(minV, float64(n.CPUPercent))
		}
		if after := maxV - minV; after < bestSpread {
			best, bestSpread = i, after
		} else {
			notes = append(notes, fmt.Sprintf("%s/%s (%.0fm): spread would be %.1f", p.Namespace, p.Name, *p.CPUMilli, after))
		}
	}
	sort.Strings(notes)
	if best < 0 {
		reason := head + "; no single measured move reduces the spread"
		if len(notes) > 0 {
			reason += " (" + strings.Join(notes, "; ") + ")"
		}
		return nil, reason
	}
	p := pods[best]
	reason := fmt.Sprintf("%s; move %s/%s (measured %.0fm cpu): spread %.1f -> %.1f points by measured pod usage", head,
		p.Namespace, p.Name, *p.CPUMilli, spread, bestSpread)
	return []types.MigrationPlan{{PodName: p.Name, PodNamespace: p.Namespace, SourceNode: hi.NodeName, TargetNode: lo.NodeName,
		Reason: reason, Priority: 100, EstimatedImprovement: spread - bestSpread}}, reason
}

// candidateNodeNames 는 효과 판정 대상 노드다(요청 TargetNodes, 없으면 분석된 노드 전체).
func candidateNodeNames(job *LoadbalancingJob, state *types.ClusterState) []string {
	if len(job.Request.TargetNodes) > 0 {
		return append([]string(nil), job.Request.TargetNodes...)
	}
	out := make([]string, 0, len(state.Nodes))
	for _, n := range state.Nodes {
		out = append(out, n.NodeName)
	}
	return out
}

const loadbalanceEffectBasis = "node_cpu_util_spread_points"

// judgeLoadbalanceEffect 는 이동 결과로 효과를 판정해 상태에 기록하고 [P6] loadbalance 줄을 남긴다.
func (lc *LoadbalancingController) judgeLoadbalanceEffect(job *LoadbalancingJob, judge LoadbalanceEffectJudge, before types.OperatorEffectSample,
	nodes []string, outcomes []LoadbalanceMoveOutcome, planned int) {
	var lastMoved time.Time
	trace, succeeded, skipped, failed := "-", 0, 0, 0
	var reasons []string
	for _, o := range outcomes {
		switch moveResultStatus(o) {
		case "success":
			succeeded++
		case "skipped":
			skipped++
		default:
			failed++
		}
		if o.Moved && o.FinishedAt.After(lastMoved) {
			lastMoved = o.FinishedAt
		}
		if o.TraceID != "" && trace == "-" && o.Moved {
			trace = o.TraceID
		}
		if o.Reason != "" {
			reasons = append(reasons, o.Status+": "+o.Reason)
		}
	}
	extra := fmt.Sprintf("moves_planned=%d moves_succeeded=%d moves_failed=%d moves_skipped=%d nodes=%s loadbalancing=%s",
		planned, succeeded, failed, skipped, strings.Join(nodes, ","), job.ID)
	if lastMoved.IsZero() {
		lc.jobsMux.Lock()
		job.Details.EffectState = types.EffectStateNoneRecorded
		lc.jobsMux.Unlock()
		reason := "no move finished through the migration closed loop; effect not judged"
		if len(outcomes) == 0 && before.UnavailableReason != "" {
			reason = before.UnavailableReason + "; effect not judged"
		}
		if len(reasons) > 0 {
			reason += " (" + strings.Join(reasons, "; ") + ")"
		}
		eff := types.OperatorEffectV1{Operator: "loadbalance", Effect: types.EffectUnknown, Basis: loadbalanceEffectBasis, Before: &before,
			Verification: types.VerificationUnverified, Reason: reason}
		lc.logP6(trace, &eff, "no_move", extra)
		return
	}
	lc.jobsMux.Lock()
	job.Details.EffectState = types.EffectStatePending
	lc.jobsMux.Unlock()
	var eff types.OperatorEffectV1
	if judge == nil {
		now := time.Now()
		b := before
		eff = types.OperatorEffectV1{Operator: "loadbalance", Effect: types.EffectUnknown, Basis: loadbalanceEffectBasis, Before: &b,
			Verification: types.VerificationUnverified, Reason: "loadbalance effect judge (metrics.k8s.io) is not configured",
			ActedAt: &lastMoved, JudgedAt: &now}
	} else {
		eff = judge.JudgeLoadbalance(job.ctx, before, lastMoved)
	}
	if eff.TraceID == "" {
		eff.TraceID = trace
	}
	lc.jobsMux.RLock()
	rollbackOn := lc.rollbackEnabled
	lc.jobsMux.RUnlock()
	act := beginRollback(&eff, rollbackOn, LoadbalanceRollbackSwitch)
	// 상태에는 복사본을 둔다(롤백 중 eff 를 바꿔도 GET 과 경합하지 않게). 롤백 중에는 rollback_pending 이 보인다.
	judged := eff
	lc.jobsMux.Lock()
	job.Details.Effect = &judged
	job.Details.EffectState = types.EffectStateJudged
	lc.jobsMux.Unlock()
	if act {
		lc.rollbackMoves(job, &eff, outcomes)
		final := eff
		lc.jobsMux.Lock()
		job.Details.Effect = &final
		lc.jobsMux.Unlock()
	}
	lc.logP6(eff.TraceID, &eff, "succeeded", extra)
}

// rollbackMoves 는 DEGRADED 뒤 이 작업이 옮긴 파드를 하나씩(역순) 출발 노드로 되돌린다. 이동은 같은 migration closed
// loop 실행기로만 한다 — 실행기가 없으면 rollback_failed + 사유(직접 MigrationController 를 부르지 않는다).
func (lc *LoadbalancingController) rollbackMoves(job *LoadbalancingJob, eff *types.OperatorEffectV1, outcomes []LoadbalanceMoveOutcome) {
	moves, _ := lc.deps()
	rbx, ok := moves.(LoadbalanceRollbackExecutor)
	if moves == nil || !ok {
		setRollback(eff, types.ActionResultRollbackFailed, "migration closed loop rollback executor is not configured; moved pods stay on their new nodes")
		return
	}
	var moved []LoadbalanceMoveOutcome
	for _, o := range outcomes {
		if o.Moved {
			moved = append(moved, o)
		}
	}
	if len(moved) == 0 {
		setRollback(eff, types.ActionResultRollbackSkipped, "no pod of this job is still moved (nothing to move back)")
		return
	}
	var done, failed []string
	for i := len(moved) - 1; i >= 0; i-- {
		o := moved[i]
		start := time.Now()
		rb := LoadbalanceRollback{JobID: job.ID, OriginalActionID: o.ActionID, TraceID: o.TraceID, Namespace: o.Namespace, PodName: o.PodName, From: o.To, To: o.From}
		log.Printf("trace_id=%s Loadbalancing %s rollback %s/%s %s -> %s (rollback_of=%s)", orDash(o.TraceID), job.ID, o.Namespace, o.PodName, rb.From, rb.To, orDash(o.ActionID))
		out := rbx.RollbackMove(job.ctx, rb)
		end := time.Now()
		res := types.MigrationResult{MigrationID: out.ActionID, ActionID: out.ActionID, ActionStatus: out.Status, PodName: o.PodName,
			PodNamespace: o.Namespace, SourceNode: rb.From, TargetNode: rb.To, Status: moveResultStatus(out), StartTime: start, EndTime: end,
			Duration: end.Sub(start).Seconds()}
		pod := o.Namespace + "/" + o.PodName
		if out.Succeeded {
			done = append(done, fmt.Sprintf("%s %s -> %s", pod, rb.From, rb.To))
		} else {
			res.ErrorMessage = out.Reason
			failed = append(failed, fmt.Sprintf("%s: %s %s", pod, orDash(out.Status), out.Reason))
		}
		lc.jobsMux.Lock()
		job.Details.RollbackMigrations = append(job.Details.RollbackMigrations, res)
		lc.jobsMux.Unlock()
	}
	if len(failed) > 0 {
		setRollback(eff, types.ActionResultRollbackFailed, fmt.Sprintf("moved back %d of %d pod(s); not moved back: %s", len(done), len(moved), strings.Join(failed, "; ")))
		return
	}
	setRollback(eff, types.ActionResultRolledBack, "effect DEGRADED; moved back through the migration closed loop: "+strings.Join(done, ", "))
}

func (lc *LoadbalancingController) logP6(trace string, eff *types.OperatorEffectV1, status, extra string) {
	if trace == "" {
		trace = "-"
	}
	log.Printf("trace_id=%s [P6] %s", trace, eff.P6Line(status, extra))
}

// moveResultStatus 는 이동 결과의 MigrationResult.Status 다: success(끝까지 성공), failed(실행됐으나 실패·시간 초과·
// 효과 악화로 롤백 판정), skipped(실행되지 않음: cooldown·안티 진동·실행 꺼짐·대상 부적합·closed loop 없음).
func moveResultStatus(o LoadbalanceMoveOutcome) string {
	if o.Succeeded {
		return "success"
	}
	switch types.ActionResultStatus(o.Status) {
	case types.ActionResultFailed, types.ActionResultTimedOut, types.ActionResultRollbackNotSupported,
		types.ActionResultRolledBack, types.ActionResultRollbackFailed, types.ActionResultRollbackPending:
		return "failed"
	}
	if o.Status == "not_finished" {
		return "failed"
	}
	return "skipped"
}
