// Package operatorfacade — 논문 실험: 스토리지 진단(queue_contention) 근거 기록과 storage_wait_ratio 전후 효과 판정 시험.
package operatorfacade

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// diagRepo 는 before 조회(GetLatestByTrace)에는 이동 전 스냅샷만, 이력 조회에는 전부 돌려준다.
type diagRepo struct {
	listRepo
	cut time.Time
}

func (r *diagRepo) GetLatestByTrace(_ context.Context, trace string) (*types.StorageSnapshotV1, error) {
	var latest *types.StorageSnapshotV1
	for _, s := range r.items {
		if s.TraceID == trace && !s.CollectedAt.After(r.cut) && (latest == nil || s.CollectedAt.After(latest.CollectedAt)) {
			latest = s
		}
	}
	return latest, nil
}

// waitSnap 은 storage_wait_ratio 를 실측(measured)으로 가진 60초 구간 스냅샷이다.
func diagWaitSnap(id, pod, node string, at time.Time, ratio float64) *types.StorageSnapshotV1 {
	s := windowSnap(id, pod, node, at, 100)
	v := ratio
	s.Metrics.StorageWaitRatio = types.MetricSample{Value: &v, Availability: "available", Quality: "measured", Source: "io.pressure some Δtotal/구간", Scope: "pod"}
	return s
}

func triggerEvidence() map[string]interface{} {
	return map[string]interface{}{
		"storage_wait_ratio": 0.93, "threshold": 0.2,
		"met_conditions": []interface{}{map[string]interface{}{"name": "node_queue_depth", "value": 3.1, "threshold": 2.0}},
		"detections":     []interface{}{"2026-10-26T01:00:00Z", "2026-10-26T01:01:00Z", "2026-10-26T01:02:00Z"},
		"snapshot_ids":   []interface{}{"s1", "s2", "s3"},
		"rule":           "queue_contention", "rules_version": "inefficiency-rules-v1",
	}
}

func diagPlan(before []float64) *types.ActionPlanV1 {
	plan := testMigrationPlan()
	plan.Parameters[paramTriggerCause] = triggerCauseQueueContention
	plan.Parameters[paramTriggerEvidence] = triggerEvidence()
	if before != nil {
		plan.Parameters[paramBeforeStorageWaitSamples] = before
	}
	return plan
}

func diagConfig() StorageDiagEffectConfig {
	return StorageDiagEffectConfig{Enabled: true, Window: 5 * time.Minute, MinImprovement: 0.10}
}

func TestStorageDiagEffectConfigFromEnvDefaults(t *testing.T) {
	t.Setenv("STORAGE_DIAG_EFFECT_ENABLED", "")
	t.Setenv("STORAGE_DIAG_EFFECT_WINDOW_SECONDS", "")
	t.Setenv("STORAGE_DIAG_EFFECT_MIN_IMPROVEMENT", "")
	c := StorageDiagEffectConfigFromEnv()
	if c.Enabled || c.Window != 300*time.Second || c.MinImprovement != 0.10 || c.IngestGrace != 15*time.Second {
		t.Fatalf("defaults = %+v", c)
	}
	t.Setenv("STORAGE_DIAG_EFFECT_ENABLED", "true")
	t.Setenv("STORAGE_DIAG_EFFECT_WINDOW_SECONDS", "120")
	t.Setenv("STORAGE_DIAG_EFFECT_MIN_IMPROVEMENT", "0.2")
	c = StorageDiagEffectConfigFromEnv()
	if !c.Enabled || c.Window != 120*time.Second || c.MinImprovement != 0.2 {
		t.Fatalf("env = %+v", c)
	}
}

// 근거 기록은 스위치와 무관하게 항상 켜져 있다(키가 없으면 아무것도 더하지 않는다).
func TestTriggerEvidenceCopiedIntoResult(t *testing.T) {
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
	plan := diagPlan([]float64{0.9, 0.95})
	result, err := service.Execute(context.Background(), plan)
	if err != nil || result.Status != types.ActionResultSucceeded {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	if result.Result[paramTriggerCause] != "queue_contention" {
		t.Fatalf("trigger_cause not copied: %#v", result.Result)
	}
	ev, ok := result.Result[paramTriggerEvidence].(map[string]interface{})
	if !ok || ev["storage_wait_ratio"] != 0.93 || ev["rules_version"] != "inefficiency-rules-v1" {
		t.Fatalf("trigger_evidence not copied: %#v", result.Result[paramTriggerEvidence])
	}
	if s, ok := result.Result[paramBeforeStorageWaitSamples].([]float64); !ok || len(s) != 2 {
		t.Fatalf("before samples not copied: %#v", result.Result[paramBeforeStorageWaitSamples])
	}
	// 스위치 off: 효과 판정 키는 없다.
	for k := range result.Result {
		if strings.HasPrefix(k, "storage_wait_") {
			t.Fatalf("effect key %s must not be recorded when switch is off", k)
		}
	}
	// 영속 접수(pending) 결과에도 같은 근거가 실린다.
	pending := pendingResultFor(plan, time.Now())
	if pending.Result[paramTriggerCause] != "queue_contention" || pending.Result[paramTriggerEvidence] == nil {
		t.Fatalf("pending result lacks trigger evidence: %#v", pending.Result)
	}
}

func TestTriggerEvidenceLine(t *testing.T) {
	line := triggerLogLine(diagPlan([]float64{0.9}))
	want := "trigger cause=queue_contention storage_wait_ratio=0.93 threshold=0.2 met=node_queue_depth(3.1>=2) detections=2026-10-26T01:00:00Z,2026-10-26T01:01:00Z,2026-10-26T01:02:00Z"
	if !strings.HasPrefix(line, want) {
		t.Fatalf("line=%q\nwant prefix %q", line, want)
	}
	plain := testMigrationPlan()
	plain.Parameters[paramTriggerCause] = "queue_contention"
	if l := triggerLogLine(plain); !strings.Contains(l, "storage_wait_ratio=unavailable") || !strings.Contains(l, "detections=unavailable") {
		t.Fatalf("missing evidence must be stated, line=%q", l)
	}
}

// 키가 없는 plan 은 결과가 기존과 같다.
func TestTriggerEvidenceAbsentLeavesResultUntouched(t *testing.T) {
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
	service.StorageDiagEffect = diagConfig()
	result, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Result) != 0 {
		t.Fatalf("result must stay empty without trigger keys: %#v", result.Result)
	}
	if triggerLogLine(testMigrationPlan()) != "" {
		t.Fatalf("no trigger line without trigger_cause")
	}
}

// 스위치 off: queue_contention 이어도 결과(검증·효과)는 근거 키 외에 기존과 같다.
func TestStorageDiagEffectSwitchOffUnchanged(t *testing.T) {
	run := func(plan *types.ActionPlanV1) *types.ActionResultV1 {
		service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
		r, err := service.Execute(context.Background(), plan)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	base := run(testMigrationPlan())
	diag := run(diagPlan([]float64{0.9}))
	if base.Verification != diag.Verification || base.VerificationReason != diag.VerificationReason || base.Effect.Classification != diag.Effect.Classification || base.Status != diag.Status {
		t.Fatalf("switch off changed outcome: base=%q/%q/%s diag=%q/%q/%s", base.Verification, base.VerificationReason, base.Effect.Classification, diag.Verification, diag.VerificationReason, diag.Effect.Classification)
	}
	for _, k := range []string{paramTriggerCause, paramTriggerEvidence, paramBeforeStorageWaitSamples} {
		delete(diag.Result, k)
	}
	if len(diag.Result) != 0 {
		t.Fatalf("switch off must add nothing beyond the evidence: %#v", diag.Result)
	}
}

// 스위치 on + queue_contention: 이동 완료 뒤 구간을 기다린 다음, 이동된 파드(대상 노드)의 실측 값으로 판정한다.
func TestStorageDiagEffectImprovedEndToEnd(t *testing.T) {
	moved := time.Date(2026, 10, 26, 2, 0, 0, 0, time.UTC)
	repo := &diagRepo{cut: moved, listRepo: listRepo{items: []*types.StorageSnapshotV1{
		diagWaitSnap("before", "ml/pod-1", "node-source", moved.Add(-time.Minute), 0.9),
		diagWaitSnap("a1", "ml/pod-1-migrated", "node-target", moved.Add(10*time.Millisecond), 0.2),
		diagWaitSnap("a2", "ml/pod-1-migrated", "node-target", moved.Add(20*time.Millisecond), 0.1),
	}}}
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
	service.Snapshots = repo
	service.Now = func() time.Time { return moved }
	service.StorageDiagEffect = StorageDiagEffectConfig{Enabled: true, Window: 30 * time.Millisecond, MinImprovement: 0.10}
	result, err := service.Execute(context.Background(), diagPlan([]float64{0.8, 0.9, 1.0}))
	if err != nil || result.Status != types.ActionResultSucceeded {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	r := result.Result
	if r["storage_wait_verdict"] != storageVerdictImproved || result.Verification != types.VerificationVerified || result.VerificationReason != "" {
		t.Fatalf("verdict=%v verification=%q/%q result=%#v", r["storage_wait_verdict"], result.Verification, result.VerificationReason, r)
	}
	// 같은 길이: after 2개 → before 마지막 2개(0.9, 1.0) 평균 0.95, after 평균 0.15
	if !near(r["storage_wait_before_mean"], 0.95) || !near(r["storage_wait_after_mean"], 0.15) || r["storage_wait_n_before"] != 2 || r["storage_wait_n_after"] != 2 {
		t.Fatalf("means/counts wrong: %#v", r)
	}
	if !near(r["storage_wait_change_pct"], (0.15-0.95)/0.95*100) {
		t.Fatalf("change pct = %v", r["storage_wait_change_pct"])
	}
	if r["source_node"] != "node-source" || r["target_node"] != "node-target" || r["verification_basis"] != "storage_wait_ratio" {
		t.Fatalf("nodes/basis: %#v", r)
	}
	w, ok := r["storage_wait_after_window"].(map[string]interface{})
	if !ok || w["start"] == nil || w["end"] == nil {
		t.Fatalf("after window not recorded: %#v", r["storage_wait_after_window"])
	}
	// ConfigMap 영속(JSON) 가능해야 한다.
	if _, err := json.Marshal(result); err != nil {
		t.Fatal(err)
	}
}

func near(v interface{}, want float64) bool {
	f, ok := v.(float64)
	return ok && f > want-1e-9 && f < want+1e-9
}

func judgeWith(t *testing.T, before []float64, snaps []*types.StorageSnapshotV1, moved time.Time) map[string]interface{} {
	t.Helper()
	s := MigrationClosedLoop{Snapshots: &listRepo{items: snaps}, StorageDiagEffect: diagConfig(), Now: func() time.Time { return moved.Add(10 * time.Minute) }}
	plan := diagPlan(before)
	plan.Parameters[migratedPodParam] = "pod-1-migrated"
	out := s.judgeStorageWaitEffect(context.Background(), plan, moved)
	return out.Fields
}

func TestStorageDiagEffectNotImproved(t *testing.T) {
	moved := time.Date(2026, 10, 26, 2, 0, 0, 0, time.UTC)
	r := judgeWith(t, []float64{0.5, 0.5}, []*types.StorageSnapshotV1{
		diagWaitSnap("a1", "ml/pod-1-migrated", "node-target", moved.Add(time.Minute), 0.48),
		diagWaitSnap("a2", "ml/pod-1-migrated", "node-target", moved.Add(2*time.Minute), 0.47),
	}, moved)
	// 0.475 > 0.5×0.9 = 0.45 → not_improved (10% 기준)
	if r["storage_wait_verdict"] != storageVerdictNotImproved {
		t.Fatalf("verdict=%v %#v", r["storage_wait_verdict"], r)
	}
}

func TestStorageDiagEffectUnverifiedWithoutAfterSamples(t *testing.T) {
	moved := time.Date(2026, 10, 26, 2, 0, 0, 0, time.UTC)
	r := judgeWith(t, []float64{0.9}, []*types.StorageSnapshotV1{
		diagWaitSnap("old", "ml/pod-1", "node-source", moved.Add(-time.Minute), 0.9),
	}, moved)
	if r["storage_wait_verdict"] != types.VerificationUnverified || !strings.Contains(r["storage_wait_verdict_reason"].(string), "no measured storage_wait_ratio") {
		t.Fatalf("%#v", r)
	}
	if _, ok := r["storage_wait_after_mean"]; ok {
		t.Fatalf("after mean must not be fabricated: %#v", r)
	}
}

func TestStorageDiagEffectUnverifiedWithoutBeforeSamples(t *testing.T) {
	moved := time.Date(2026, 10, 26, 2, 0, 0, 0, time.UTC)
	snaps := []*types.StorageSnapshotV1{diagWaitSnap("a1", "ml/pod-1-migrated", "node-target", moved.Add(time.Minute), 0.1)}
	for name, before := range map[string][]float64{"absent": nil, "empty": {}} {
		r := judgeWith(t, before, snaps, moved)
		if r["storage_wait_verdict"] != types.VerificationUnverified || !strings.Contains(r["storage_wait_verdict_reason"].(string), "before_storage_wait_samples") {
			t.Fatalf("%s: %#v", name, r)
		}
		if _, ok := r["storage_wait_before_mean"]; ok {
			t.Fatalf("%s: before mean must not be fabricated: %#v", name, r)
		}
	}
}

// before 는 마지막 n 개(n = after 개수)만 쓴다. before 가 더 적으면 after 의 앞쪽 n 개를 쓴다.
func TestStorageDiagEffectSameLengthSelection(t *testing.T) {
	moved := time.Date(2026, 10, 26, 2, 0, 0, 0, time.UTC)
	after3 := []*types.StorageSnapshotV1{
		diagWaitSnap("a3", "ml/pod-1-migrated", "node-target", moved.Add(3*time.Minute), 0.3),
		diagWaitSnap("a1", "ml/pod-1-migrated", "node-target", moved.Add(time.Minute), 0.1),
		diagWaitSnap("a2", "ml/pod-1-migrated", "node-target", moved.Add(2*time.Minute), 0.2),
	}
	r := judgeWith(t, []float64{9, 9, 0.4, 0.5, 0.6}, after3, moved)
	if !near(r["storage_wait_before_mean"], 0.5) || r["storage_wait_n_before"] != 3 || r["storage_wait_n_before_available"] != 5 {
		t.Fatalf("before selection: %#v", r)
	}
	if !near(r["storage_wait_after_mean"], 0.2) || r["storage_wait_n_after"] != 3 || r["storage_wait_n_after_available"] != 3 {
		t.Fatalf("after selection: %#v", r)
	}
	r = judgeWith(t, []float64{0.6}, after3, moved)
	if !near(r["storage_wait_after_mean"], 0.1) || r["storage_wait_n_after"] != 1 || r["storage_wait_n_before"] != 1 {
		t.Fatalf("after must be cut to before length (earliest first): %#v", r)
	}
}

// 실측(available+measured, stale 아님)이고 이동된 파드·대상 노드·이동 뒤 효과 구간 안의 값만 쓴다.
func TestStorageDiagEffectUsesOnlyMeasuredSamples(t *testing.T) {
	moved := time.Date(2026, 10, 26, 2, 0, 0, 0, time.UTC)
	proxy := diagWaitSnap("proxy", "ml/pod-1-migrated", "node-target", moved.Add(time.Minute), 0.0)
	proxy.Metrics.StorageWaitRatio.Availability, proxy.Metrics.StorageWaitRatio.Quality = "partial", "proxy"
	stale := diagWaitSnap("stale", "ml/pod-1-migrated", "node-target", moved.Add(time.Minute), 0.0)
	stale.Metrics.StorageWaitRatio.Stale = true
	unavail := diagWaitSnap("unavail", "ml/pod-1-migrated", "node-target", moved.Add(time.Minute), 0.0)
	unavail.Metrics.StorageWaitRatio = types.MetricSample{Availability: "unavailable", Quality: "missing", Reason: "no io.pressure"}
	r := judgeWith(t, []float64{0.9}, []*types.StorageSnapshotV1{
		proxy, stale, unavail,
		diagWaitSnap("other-pod", "ml/other", "node-target", moved.Add(time.Minute), 0.0),
		diagWaitSnap("source-node", "ml/pod-1-migrated", "node-source", moved.Add(time.Minute), 0.0),
		diagWaitSnap("before-move", "ml/pod-1-migrated", "node-target", moved.Add(-time.Second), 0.0),
		diagWaitSnap("after-window", "ml/pod-1-migrated", "node-target", moved.Add(6*time.Minute), 0.0),
		diagWaitSnap("ok", "ml/pod-1-migrated", "node-target", moved.Add(2*time.Minute), 0.3),
	}, moved)
	if !near(r["storage_wait_after_mean"], 0.3) || r["storage_wait_n_after_available"] != 1 {
		t.Fatalf("only the measured migrated-pod sample may be used: %#v", r)
	}
	if r["storage_wait_after_not_measured"] != 3 {
		t.Fatalf("non-measured candidates must be counted: %#v", r)
	}
}

// 효과 구간 대기는 판정 대기 예산에 들어가고, 재시작 뒤 polling 재개 deadline 에도 더해진다.
func TestStorageDiagEffectWaitIsInBudget(t *testing.T) {
	s := MigrationClosedLoop{StorageDiagEffect: StorageDiagEffectConfig{Enabled: true, Window: 300 * time.Second, IngestGrace: 15 * time.Second}}
	if got := s.storageEffectBudget(diagPlan([]float64{0.9})); got < 315*time.Second {
		t.Fatalf("budget=%s", got)
	}
	if got := s.storageEffectBudget(testMigrationPlan()); got != 0 {
		t.Fatalf("no budget without queue_contention: %s", got)
	}
	s.StorageDiagEffect.Enabled = false
	if got := s.storageEffectBudget(diagPlan([]float64{0.9})); got != 0 {
		t.Fatalf("no budget when off: %s", got)
	}

	runner := &closedLoopRunner{observation: MigrationObservation{Succeeded: true}}
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, runner)
	service.StorageDiagEffect = StorageDiagEffectConfig{Enabled: true, Window: time.Hour}
	service.Deadline = 10 * time.Millisecond
	plan := diagPlan([]float64{0.9})
	plan.BeforeSnapshotRef = "missing@1"
	running := &types.ActionResultV1{OperatorID: "migration-1", Status: types.ActionResultRunning, StartedAt: time.Now().UTC().Add(-time.Minute)}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	result, err := service.pollAndFinalize(ctx, plan, running)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status == types.ActionResultTimedOut || runner.observeCalls == 0 {
		t.Fatalf("resumed polling inside the effect window must observe, not time out: %s calls=%d", result.Status, runner.observeCalls)
	}
}
