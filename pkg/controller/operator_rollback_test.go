package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/types"

	"github.com/stretchr/testify/mock"
)

func TestOperatorRollbackSwitchesDefaultOff(t *testing.T) {
	s := LoadOperatorRollbackSwitches(func(string) string { return "" })
	if s.Scaling || s.Loadbalance || s.Caching || s.Provisioning {
		t.Fatalf("all rollback switches must default to off: %+v", s)
	}
	env := map[string]string{"SCALING_ROLLBACK_ENABLED": "true", "LOADBALANCE_ROLLBACK_ENABLED": "TRUE",
		"CACHING_ROLLBACK_ENABLED": " true ", "PROVISIONING_ROLLBACK_ENABLED": "yes"}
	s = LoadOperatorRollbackSwitches(func(k string) string { return env[k] })
	if !s.Scaling || !s.Loadbalance || !s.Caching || s.Provisioning {
		t.Fatalf("only the literal true enables a switch: %+v", s)
	}
}

func TestBeginRollbackOnlyDegradedAndOnlyWhenEnabled(t *testing.T) {
	for _, e := range []string{types.EffectImproved, types.EffectNoEffect, types.EffectUnknown} {
		eff := types.OperatorEffectV1{Effect: e}
		if beginRollback(&eff, true, "X_ROLLBACK_ENABLED") || eff.RollbackRequired || eff.RollbackStatus != types.RollbackNotRequired || eff.RollbackReason == "" {
			t.Fatalf("%s must never roll back: %+v", e, eff)
		}
	}
	eff := types.OperatorEffectV1{Effect: types.EffectDegraded}
	if beginRollback(&eff, false, "X_ROLLBACK_ENABLED") || !eff.RollbackRequired ||
		eff.RollbackStatus != string(types.ActionResultRollbackNotSupported) || !strings.Contains(eff.RollbackReason, "X_ROLLBACK_ENABLED=false") {
		t.Fatalf("switch off: record required + disabled, never act: %+v", eff)
	}
	eff = types.OperatorEffectV1{Effect: types.EffectDegraded}
	if !beginRollback(&eff, true, "X_ROLLBACK_ENABLED") || !eff.RollbackRequired || eff.RollbackStatus != string(types.ActionResultRollbackPending) {
		t.Fatalf("switch on + DEGRADED must act: %+v", eff)
	}
}

// degradedScalingJudge 는 판정 결과를 정해 돌려주는 ScalingEffectJudge 대역이다.
type degradedScalingJudge struct{ effect string }

func (f degradedScalingJudge) CaptureScalingBefore(ctx context.Context, ns, name, kind string, replicas int32) (types.OperatorEffectSample, string) {
	v := 50.0
	return types.OperatorEffectSample{Value: &v}, "tr-s"
}

func (f degradedScalingJudge) JudgeScaling(ctx context.Context, ns, name, kind string, before types.OperatorEffectSample, rb, ra int32, scaledAt time.Time) types.OperatorEffectV1 {
	a := 70.0
	now := time.Now()
	return types.OperatorEffectV1{Operator: "scaling", Effect: f.effect, Basis: "per_pod_cpu_util_vs_request_pct", Before: &before,
		After: &types.OperatorEffectSample{Value: &a}, Verification: types.VerificationVerified, Reason: "judged", JudgedAt: &now}
}

func scaleAndJudge(t *testing.T, k *MockK8sClient, effect string, enabled bool) (*types.AutoscalingResponse, string) {
	t.Helper()
	buf := captureLog(t)
	ac := NewAutoscalingController(k)
	ac.SetScalingEffectJudge(degradedScalingJudge{effect: effect})
	ac.SetRollbackEnabled(enabled)
	job := newScalingJob(t, ac)
	if !ac.applyScale(job, 1, 3, 3) {
		t.Fatal("scale must be applied")
	}
	resp := waitEffectState(t, ac, job.ID, types.EffectStateJudged)
	return resp, buf.String()
}

func TestScalingRollbackDisabledRecordsWithoutActing(t *testing.T) {
	k := new(MockK8sClient)
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(3)).Return(nil)
	resp, line := scaleAndJudge(t, k, types.EffectDegraded, false)
	e := resp.Details.Effect
	if !e.RollbackRequired || e.RollbackStatus != string(types.ActionResultRollbackNotSupported) || !strings.Contains(e.RollbackReason, "SCALING_ROLLBACK_ENABLED=false") {
		t.Fatalf("effect %+v", e)
	}
	k.AssertNotCalled(t, "ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(1))
	if !strings.Contains(line, "[P6] scaling result status=succeeded effect=DEGRADED") || !strings.Contains(line, "rollback=disabled(SCALING_ROLLBACK_ENABLED=false)") {
		t.Fatalf("P6 line:\n%s", line)
	}
}

func TestScalingRollbackRestoresReplicasBeforeOnDegraded(t *testing.T) {
	k := new(MockK8sClient)
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(3)).Return(nil).Once()
	k.On("GetWorkloadReplicas", mock.Anything, "ns", "w", "deployment").Return(int32(3), nil)
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(1)).Return(nil).Once()
	resp, line := scaleAndJudge(t, k, types.EffectDegraded, true)
	e := resp.Details.Effect
	if !e.RollbackRequired || e.RollbackStatus != string(types.ActionResultRolledBack) || !strings.Contains(e.RollbackReason, "3 -> 1") {
		t.Fatalf("effect %+v", e)
	}
	if resp.Details.DesiredReplicas != 1 {
		t.Fatalf("desired replicas after rollback = %d, want 1", resp.Details.DesiredReplicas)
	}
	k.AssertCalled(t, "ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(1))
	if !strings.Contains(line, "rollback=rolled_back") || !strings.Contains(line, "replicas_before=1 replicas_after=3") {
		t.Fatalf("P6 line:\n%s", line)
	}
}

func TestScalingRollbackSkippedWhenReplicasChangedSinceTheScale(t *testing.T) {
	k := new(MockK8sClient)
	k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(3)).Return(nil)
	k.On("GetWorkloadReplicas", mock.Anything, "ns", "w", "deployment").Return(int32(5), nil)
	resp, line := scaleAndJudge(t, k, types.EffectDegraded, true)
	e := resp.Details.Effect
	if e.RollbackStatus != string(types.ActionResultRollbackSkipped) || !strings.Contains(e.RollbackReason, "now 5") {
		t.Fatalf("effect %+v", e)
	}
	k.AssertNotCalled(t, "ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(1))
	if !strings.Contains(line, "rollback=skipped(") {
		t.Fatalf("P6 line:\n%s", line)
	}
}

func TestScalingNoEffectAndUnknownNeverRollBack(t *testing.T) {
	for _, eff := range []string{types.EffectNoEffect, types.EffectUnknown} {
		k := new(MockK8sClient)
		k.On("ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(3)).Return(nil)
		resp, line := scaleAndJudge(t, k, eff, true)
		e := resp.Details.Effect
		if e.RollbackRequired || e.RollbackStatus != types.RollbackNotRequired {
			t.Fatalf("%s: effect %+v", eff, e)
		}
		k.AssertNotCalled(t, "GetWorkloadReplicas", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		k.AssertNotCalled(t, "ScaleWorkload", mock.Anything, "ns", "w", "deployment", int32(1))
		if !strings.Contains(line, "rollback=not_required") {
			t.Fatalf("P6 line:\n%s", line)
		}
	}
}

// degradedLBJudge 는 정해진 판정을 돌려주는 LoadbalanceEffectJudge 대역이다.
type degradedLBJudge struct{ effect string }

func (f degradedLBJudge) CaptureLoadbalanceBefore(ctx context.Context, nodes []string) types.OperatorEffectSample {
	v := 65.0
	return types.OperatorEffectSample{Value: &v}
}

func (f degradedLBJudge) JudgeLoadbalance(ctx context.Context, before types.OperatorEffectSample, actedAt time.Time) types.OperatorEffectV1 {
	a := 80.0
	now := time.Now()
	return types.OperatorEffectV1{Operator: "loadbalance", Effect: f.effect, Basis: "node_cpu_util_spread_points", Before: &before,
		After: &types.OperatorEffectSample{Value: &a}, Verification: types.VerificationVerified, Reason: "judged", JudgedAt: &now}
}

// rollbackMoves 는 LoadbalanceRollbackExecutor 까지 구현한 fakeMoves 다.
type rollbackMoves struct {
	*fakeMoves
	rbOutcome LoadbalanceMoveOutcome
	rollbacks []LoadbalanceRollback
}

func (f *rollbackMoves) RollbackMove(ctx context.Context, rb LoadbalanceRollback) LoadbalanceMoveOutcome {
	f.mu.Lock()
	f.rollbacks = append(f.rollbacks, rb)
	f.mu.Unlock()
	return f.rbOutcome
}

func lbMoved() *fakeMoves {
	return &fakeMoves{movable: map[string][]MovablePod{"w1": {{Namespace: "ml", Name: "busy", CPUMilli: f64(2400)}}},
		outcome: LoadbalanceMoveOutcome{ActionID: "migration-lb-1", Status: "succeeded", Succeeded: true, Moved: true, TraceID: "tr-9",
			FinishedAt: time.Now().Add(-time.Second)}}
}

func runLB(t *testing.T, moves LoadbalanceMoveExecutor, effect string, enabled bool) (*types.LoadbalancingDetails, string) {
	t.Helper()
	buf := captureLog(t)
	k := &lbK8s{MockK8sClient: new(MockK8sClient), cpu: map[string]int32{"w1": 85, "w2": 20}, mem: map[string]int32{"w1": 40, "w2": 40}}
	lc := NewLoadbalancingController(k, nil)
	lc.SetMoveExecutor(moves)
	lc.SetEffectJudge(degradedLBJudge{effect: effect})
	lc.SetRollbackEnabled(enabled)
	id, err := lc.StartLoadbalancing(spreadReq())
	if err != nil {
		t.Fatal(err)
	}
	return waitLB(t, lc, id).Details, buf.String()
}

func TestLoadbalanceRollbackDisabledRecordsWithoutMovingBack(t *testing.T) {
	m := &rollbackMoves{fakeMoves: lbMoved()}
	d, line := runLB(t, m, types.EffectDegraded, false)
	if e := d.Effect; e == nil || !e.RollbackRequired || e.RollbackStatus != string(types.ActionResultRollbackNotSupported) ||
		!strings.Contains(e.RollbackReason, "LOADBALANCE_ROLLBACK_ENABLED=false") {
		t.Fatalf("effect %+v", d.Effect)
	}
	if len(m.rollbacks) != 0 || len(d.RollbackMigrations) != 0 {
		t.Fatalf("switch off must not move back: %+v", m.rollbacks)
	}
	if !strings.Contains(line, "[P6] loadbalance result status=succeeded effect=DEGRADED") || !strings.Contains(line, "rollback=disabled(LOADBALANCE_ROLLBACK_ENABLED=false)") {
		t.Fatalf("P6 line:\n%s", line)
	}
}

func TestLoadbalanceRollbackMovesEachMovedPodBackThroughTheClosedLoop(t *testing.T) {
	m := &rollbackMoves{fakeMoves: lbMoved(), rbOutcome: LoadbalanceMoveOutcome{ActionID: "migration-rb-1", Status: "succeeded", Succeeded: true, Moved: true}}
	d, line := runLB(t, m, types.EffectDegraded, true)
	if len(m.rollbacks) != 1 {
		t.Fatalf("rollbacks = %+v", m.rollbacks)
	}
	rb := m.rollbacks[0]
	if rb.OriginalActionID != "migration-lb-1" || rb.TraceID != "tr-9" || rb.Namespace != "ml" || rb.PodName != "busy" || rb.From != "w2" || rb.To != "w1" {
		t.Fatalf("rollback move = %+v, want busy w2 -> w1 rollback_of migration-lb-1", rb)
	}
	if e := d.Effect; e.RollbackStatus != string(types.ActionResultRolledBack) || !e.RollbackRequired {
		t.Fatalf("effect %+v", e)
	}
	if len(d.RollbackMigrations) != 1 || d.RollbackMigrations[0].Status != "success" || d.RollbackMigrations[0].ActionID != "migration-rb-1" ||
		d.RollbackMigrations[0].SourceNode != "w2" || d.RollbackMigrations[0].TargetNode != "w1" {
		t.Fatalf("rollback migrations = %+v", d.RollbackMigrations)
	}
	if !strings.Contains(line, "rollback=rolled_back") {
		t.Fatalf("P6 line:\n%s", line)
	}
}

func TestLoadbalanceRollbackFailsWithReasonWithoutRollbackExecutor(t *testing.T) {
	d, line := runLB(t, lbMoved(), types.EffectDegraded, true)
	if e := d.Effect; e.RollbackStatus != string(types.ActionResultRollbackFailed) || !strings.Contains(e.RollbackReason, "not configured") {
		t.Fatalf("effect %+v", e)
	}
	if !strings.Contains(line, "rollback=rollback_failed(") {
		t.Fatalf("P6 line:\n%s", line)
	}
}

func TestLoadbalanceRollbackFailedMoveBackIsRecorded(t *testing.T) {
	m := &rollbackMoves{fakeMoves: lbMoved(), rbOutcome: LoadbalanceMoveOutcome{ActionID: "migration-rb-1", Status: "cooldown", Reason: "anti-oscillation"}}
	d, _ := runLB(t, m, types.EffectDegraded, true)
	if e := d.Effect; e.RollbackStatus != string(types.ActionResultRollbackFailed) || !strings.Contains(e.RollbackReason, "anti-oscillation") {
		t.Fatalf("effect %+v", e)
	}
}

func TestLoadbalanceNoEffectAndUnknownNeverMoveBack(t *testing.T) {
	for _, eff := range []string{types.EffectNoEffect, types.EffectUnknown} {
		m := &rollbackMoves{fakeMoves: lbMoved()}
		d, line := runLB(t, m, eff, true)
		if len(m.rollbacks) != 0 || d.Effect.RollbackRequired || d.Effect.RollbackStatus != types.RollbackNotRequired {
			t.Fatalf("%s: rollbacks=%d effect=%+v", eff, len(m.rollbacks), d.Effect)
		}
		if !strings.Contains(line, "rollback=not_required") {
			t.Fatalf("P6 line:\n%s", line)
		}
	}
}

// 실제 클라이언트가 claim 사용 파드를 답한다(main 이 넘기는 *k8s.Client 와 k8s.CacheCopier).
var (
	_ ClaimUsersReader = (*k8s.Client)(nil)
	_ ClaimUsersReader = k8s.CacheCopier{}
)

// usersCopier 는 claim 사용 파드까지 답하는 fakeCacheCopier 다(ClaimUsersReader).
type usersCopier struct {
	*fakeCacheCopier
	users []string
	err   error
}

func (u *usersCopier) PodsUsingClaim(ctx context.Context, ns, claim string) ([]string, error) {
	return u.users, u.err
}

// verifiedCacheJob 은 복사가 끝난(claim 을 만든) 캐시 작업이다.
func verifiedCacheJob(t *testing.T, copier CacheCopyRunner, enabled bool) (*CachingController, *CacheJob, string) {
	t.Helper()
	buf := captureLog(t)
	cc := NewCachingController(nil, nil)
	cc.SetCacheCopier(copier, map[string]string{"NVME": "storage-nvme", "HDD": "storage-hdd"}, time.Minute)
	cc.SetRollbackEnabled(enabled)
	resp, err := cc.CreateCache(copyRequest())
	if err != nil {
		t.Fatal(err)
	}
	waitCacheTerminal(t, cc, resp.CacheID)
	cc.cachesMux.RLock()
	job := cc.caches[resp.CacheID]
	cc.cachesMux.RUnlock()
	return cc, job, buf.String()
}

func degradedCacheEffect() types.OperatorEffectV1 {
	return types.OperatorEffectV1{Operator: "caching", Effect: types.EffectDegraded, Basis: cachingEffectBasis}
}

func TestCachingImprovedCopyRecordsRollbackNotRequired(t *testing.T) {
	f := newFakeCopier()
	_, job, out := verifiedCacheJob(t, &usersCopier{fakeCacheCopier: f}, true)
	if e := job.Details.Effect; e.RollbackRequired || e.RollbackStatus != types.RollbackNotRequired {
		t.Fatalf("effect %+v", e)
	}
	if len(f.deleted) != 0 || !strings.Contains(p6CachingLine(out), "rollback=not_required") {
		t.Fatalf("deleted=%v line=%s", f.deleted, p6CachingLine(out))
	}
}

func TestCachingRollbackDisabledKeepsTheClaim(t *testing.T) {
	f := newFakeCopier()
	cc, job, _ := verifiedCacheJob(t, &usersCopier{fakeCacheCopier: f}, false)
	eff := degradedCacheEffect()
	cc.decideCacheRollback(job, &eff)
	if !eff.RollbackRequired || eff.RollbackStatus != string(types.ActionResultRollbackNotSupported) || !strings.Contains(eff.RollbackReason, "CACHING_ROLLBACK_ENABLED=false") {
		t.Fatalf("effect %+v", eff)
	}
	if len(f.deleted) != 0 {
		t.Fatalf("switch off must not delete: %v", f.deleted)
	}
}

func TestCachingRollbackDeletesTheCreatedClaimOnlyWhenUnused(t *testing.T) {
	f := newFakeCopier()
	cc, job, _ := verifiedCacheJob(t, &usersCopier{fakeCacheCopier: f}, true)
	eff := degradedCacheEffect()
	cc.decideCacheRollback(job, &eff)
	if eff.RollbackStatus != string(types.ActionResultRolledBack) || len(f.deleted) != 1 || f.deleted[0] != "wl/trainer-cache" {
		t.Fatalf("effect %+v deleted=%v", eff, f.deleted)
	}
}

func TestCachingRollbackSkippedWhenAPodMountsTheClaim(t *testing.T) {
	f := newFakeCopier()
	cc, job, _ := verifiedCacheJob(t, &usersCopier{fakeCacheCopier: f, users: []string{"wl/trainer-1"}}, true)
	eff := degradedCacheEffect()
	cc.decideCacheRollback(job, &eff)
	if eff.RollbackStatus != string(types.ActionResultRollbackSkipped) || !strings.Contains(eff.RollbackReason, "wl/trainer-1") || len(f.deleted) != 0 {
		t.Fatalf("effect %+v deleted=%v", eff, f.deleted)
	}
	if !strings.Contains(eff.P6Line("active", ""), "rollback=skipped(") {
		t.Fatalf("P6 %s", eff.P6Line("active", ""))
	}
}

func TestCachingRollbackSkippedWhenUsersCannotBeRead(t *testing.T) {
	f := newFakeCopier()
	// 사용 여부를 확인할 수 없는 copier(ClaimUsersReader 아님)면 지우지 않는다.
	cc, job, _ := verifiedCacheJob(t, f, true)
	eff := degradedCacheEffect()
	cc.decideCacheRollback(job, &eff)
	if eff.RollbackStatus != string(types.ActionResultRollbackSkipped) || len(f.deleted) != 0 {
		t.Fatalf("effect %+v deleted=%v", eff, f.deleted)
	}
}

func TestCachingNoEffectAndUnknownNeverDelete(t *testing.T) {
	f := newFakeCopier()
	cc, job, _ := verifiedCacheJob(t, &usersCopier{fakeCacheCopier: f}, true)
	for _, e := range []string{types.EffectNoEffect, types.EffectUnknown} {
		eff := types.OperatorEffectV1{Operator: "caching", Effect: e}
		cc.decideCacheRollback(job, &eff)
		if eff.RollbackRequired || eff.RollbackStatus != types.RollbackNotRequired || len(f.deleted) != 0 {
			t.Fatalf("%s: effect %+v deleted=%v", e, eff, f.deleted)
		}
	}
}

// provRollbackK8s 는 claim 삭제와 claim 사용 파드 조회까지 하는 provK8s 다(ClaimUsersReader).
type provRollbackK8s struct {
	*provK8s
	users      []string
	pvcDeleted []string
}

func (p *provRollbackK8s) DeletePVC(ctx context.Context, ns, name string) error {
	p.mu.Lock()
	p.pvcDeleted = append(p.pvcDeleted, ns+"/"+name)
	p.mu.Unlock()
	return nil
}

func (p *provRollbackK8s) PodsUsingClaim(ctx context.Context, ns, claim string) ([]string, error) {
	return p.users, nil
}

func runProvisioning(t *testing.T, k K8sClientInterface, effect string, enabled bool) (*types.ProvisioningResponse, string) {
	t.Helper()
	buf := captureLog(t)
	pc := NewProvisioningController(k, nil, nil, nil)
	zero, after := 0.0, 0.0
	pc.SetProvisioningEffectJudge(&fakeProvisioningJudge{before: zeroSample(), eff: types.OperatorEffectV1{Operator: "provisioning", Effect: effect,
		Basis: "blocked_workload_unblocked", Verification: types.VerificationVerified, Before: &types.OperatorEffectSample{Value: &zero},
		After: &types.OperatorEffectSample{Value: &after}, Reason: "judged"}})
	pc.SetRollbackEnabled(enabled)
	resp, err := pc.CreateProvisioning(blockedReq())
	if err != nil {
		t.Fatal(err)
	}
	r := waitProvisioning(t, pc, resp.ProvisioningID, func(r *types.ProvisioningResponse) bool { return r.Details.EffectState == types.EffectStateJudged })
	return r, buf.String()
}

func TestProvisioningRollbackDisabledKeepsTheClaim(t *testing.T) {
	k := &provRollbackK8s{provK8s: &provK8s{}}
	r, line := runProvisioning(t, k, types.EffectDegraded, false)
	if e := r.Details.Effect; !e.RollbackRequired || e.RollbackStatus != string(types.ActionResultRollbackNotSupported) || !strings.Contains(e.RollbackReason, "PROVISIONING_ROLLBACK_ENABLED=false") {
		t.Fatalf("effect %+v", e)
	}
	if len(k.pvcDeleted) != 0 || !strings.Contains(line, "rollback=disabled(PROVISIONING_ROLLBACK_ENABLED=false)") {
		t.Fatalf("deleted=%v line:\n%s", k.pvcDeleted, line)
	}
}

func TestProvisioningRollbackDeletesTheCreatedClaimWhenNoPodUsesIt(t *testing.T) {
	k := &provRollbackK8s{provK8s: &provK8s{}}
	r, line := runProvisioning(t, k, types.EffectDegraded, true)
	if e := r.Details.Effect; e.RollbackStatus != string(types.ActionResultRolledBack) || strings.Join(k.pvcDeleted, ",") != "ml/w-input" {
		t.Fatalf("effect %+v deleted=%v", e, k.pvcDeleted)
	}
	if !strings.Contains(line, "[P6] provisioning result status=bound effect=DEGRADED") || !strings.Contains(line, "rollback=rolled_back") {
		t.Fatalf("P6 line:\n%s", line)
	}
}

func TestProvisioningRollbackSkippedWhenAPodUsesTheClaim(t *testing.T) {
	k := &provRollbackK8s{provK8s: &provK8s{}, users: []string{"ml/w"}}
	r, line := runProvisioning(t, k, types.EffectDegraded, true)
	if e := r.Details.Effect; e.RollbackStatus != string(types.ActionResultRollbackSkipped) || !strings.Contains(e.RollbackReason, "ml/w") || len(k.pvcDeleted) != 0 {
		t.Fatalf("effect %+v deleted=%v", e, k.pvcDeleted)
	}
	if !strings.Contains(line, "rollback=skipped(") {
		t.Fatalf("P6 line:\n%s", line)
	}
}

func TestProvisioningRollbackSkippedWithoutPodReader(t *testing.T) {
	k := &provK8s{} // ClaimUsersReader 아님 — 사용 여부를 확인할 수 없으면 지우지 않는다.
	r, _ := runProvisioning(t, k, types.EffectDegraded, true)
	if e := r.Details.Effect; e.RollbackStatus != string(types.ActionResultRollbackSkipped) || !strings.Contains(e.RollbackReason, "not configured") {
		t.Fatalf("effect %+v", e)
	}
}

func TestProvisioningNoEffectAndUnknownNeverDelete(t *testing.T) {
	for _, eff := range []string{types.EffectNoEffect, types.EffectUnknown} {
		k := &provRollbackK8s{provK8s: &provK8s{}}
		r, _ := runProvisioning(t, k, eff, true)
		if e := r.Details.Effect; e.RollbackRequired || e.RollbackStatus != types.RollbackNotRequired || len(k.pvcDeleted) != 0 {
			t.Fatalf("%s: effect %+v deleted=%v", eff, e, k.pvcDeleted)
		}
	}
}
