package controller

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// fakeStorageJudge 는 정해진 워크로드 스토리지 판정을 돌려주고 입력을 기록한다.
type fakeStorageJudge struct {
	mu    sync.Mutex
	out   WorkloadStorageEffect
	calls []WorkloadStorageEffectInput
}

func (f *fakeStorageJudge) JudgeWorkloadStorage(_ context.Context, in WorkloadStorageEffectInput) WorkloadStorageEffect {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, in)
	return f.out
}

func storageOut(effect string) WorkloadStorageEffect {
	return WorkloadStorageEffect{Effect: effect, Basis: "workload_storage_wait_ratio", Reason: "judged " + effect,
		Report: &types.ReportJudgement{Outcome: "x", Basis: "workload_storage_wait_ratio"}}
}

func runCacheWithStorage(t *testing.T, j *fakeStorageJudge, enabled bool) (*types.CachingResponse, *fakeCacheCopier, string) {
	t.Helper()
	buf := captureLog(t)
	f := newFakeCopier()
	cc := NewCachingController(nil, nil)
	cc.SetCacheCopier(&usersCopier{fakeCacheCopier: f}, map[string]string{"NVME": "storage-nvme", "HDD": "storage-hdd"}, time.Minute)
	cc.SetRollbackEnabled(enabled)
	if j != nil {
		cc.SetWorkloadStorageEffectJudge(j)
	}
	resp, err := cc.CreateCache(copyRequest())
	if err != nil {
		t.Fatal(err)
	}
	return waitCacheTerminal(t, cc, resp.CacheID), f, p6CachingLine(buf.String())
}

func TestCachingWorkloadStorageImprovedOrNoEffectKeepsTheCopyJudgement(t *testing.T) {
	for _, e := range []string{types.EffectImproved, types.EffectNoEffect, types.EffectUnknown} {
		j := &fakeStorageJudge{out: storageOut(e)}
		r, f, line := runCacheWithStorage(t, j, true)
		d := r.Details
		if d.Effect.Effect != types.EffectImproved || d.Effect.RollbackStatus != types.RollbackNotRequired || len(f.deleted) != 0 || r.Status != types.CachingStatusActive {
			t.Fatalf("%s: status %s effect %+v deleted %v", e, r.Status, d.Effect, f.deleted)
		}
		if !strings.Contains(d.Effect.Reason, "workload_storage_wait_ratio "+e+": judged "+e) || d.Effect.Report == nil {
			t.Fatalf("%s: storage judgement must be recorded: %q", e, d.Effect.Reason)
		}
		if len(j.calls) != 1 {
			t.Fatalf("%s: calls %+v", e, j.calls)
		}
		in := j.calls[0]
		if in.Operator != "caching" || in.TraceID != "tr-9" || in.Pod != "wl/trainer-0" || len(in.ExcludePods) != 1 ||
			!strings.HasPrefix(in.ExcludePods[0], "wl/cache-copy-") || in.ActedAt.IsZero() {
			t.Fatalf("%s: input %+v", e, in)
		}
		if !strings.Contains(line, "report_basis=workload_storage_wait_ratio") {
			t.Fatalf("%s: P6 %s", e, line)
		}
	}
}

func TestCachingWorkloadStorageDegradedRollsBackWhenEnabled(t *testing.T) {
	j := &fakeStorageJudge{out: storageOut(types.EffectDegraded)}
	r, f, line := runCacheWithStorage(t, j, true)
	e := r.Details.Effect
	if e.Effect != types.EffectDegraded || !strings.Contains(e.Reason, "workload_storage_wait_ratio failure: judged DEGRADED; cache_copy_verified judgement was IMPROVED") {
		t.Fatalf("effect %+v", e)
	}
	if e.RollbackStatus != string(types.ActionResultRolledBack) || len(f.deleted) != 1 || f.deleted[0] != "wl/trainer-cache" {
		t.Fatalf("rollback: %+v deleted %v", e, f.deleted)
	}
	if r.Status != types.CachingStatusInactive {
		t.Fatalf("rolled-back cache must not stay active: %s", r.Status)
	}
	if !strings.Contains(line, "effect=DEGRADED") || !strings.Contains(line, "rollback=rolled_back") {
		t.Fatalf("P6 %s", line)
	}
}

// 스위치 꺼짐: 스토리지 판정을 하지 않는다 — 기존(판정기 없음)과 같은 결과.
func TestCachingWorkloadStorageSwitchOffIsUnchanged(t *testing.T) {
	base, _, baseLine := runCacheWithStorage(t, nil, false)
	j := &fakeStorageJudge{out: storageOut(types.EffectDegraded)}
	r, f, line := runCacheWithStorage(t, j, false)
	if len(j.calls) != 0 || len(f.deleted) != 0 {
		t.Fatalf("switch off: no judgement, no deletion (calls %d deleted %v)", len(j.calls), f.deleted)
	}
	e := r.Details.Effect
	if e.Effect != types.EffectImproved || e.Reason != base.Details.Effect.Reason || e.Report != nil || r.Status != base.Status ||
		e.RollbackStatus != base.Details.Effect.RollbackStatus {
		t.Fatalf("switch off must equal the no-judge result:\n%+v\n%+v", e, base.Details.Effect)
	}
	strip := func(s string) string { // 시각·작업 ID 를 뺀 [P6] 줄 모양 비교
		i := strings.Index(s, "[P6]")
		s = s[i:]
		return s[:strings.Index(s, " reason=")]
	}
	if strings.Contains(line, "report_") || strings.Count(strip(line), " ") != strings.Count(strip(baseLine), " ") {
		t.Fatalf("P6 line changed:\n%s\n%s", line, baseLine)
	}
}

func runProvisioningWithStorage(t *testing.T, j *fakeStorageJudge, enabled bool) (*types.ProvisioningResponse, *provRollbackK8s, string) {
	t.Helper()
	buf := captureLog(t)
	k := &provRollbackK8s{provK8s: &provK8s{}}
	pc := NewProvisioningController(k, nil, nil, nil)
	zero, one := 0.0, 1.0
	pc.SetProvisioningEffectJudge(&fakeProvisioningJudge{before: zeroSample(), eff: types.OperatorEffectV1{Operator: "provisioning", Effect: types.EffectImproved,
		Basis: "blocked_workload_unblocked", Verification: types.VerificationVerified, Before: &types.OperatorEffectSample{Value: &zero},
		After: &types.OperatorEffectSample{Value: &one}, Reason: "unblocked", TraceID: "tr-p"}})
	pc.SetRollbackEnabled(enabled)
	if j != nil {
		pc.SetWorkloadStorageEffectJudge(j)
	}
	resp, err := pc.CreateProvisioning(blockedReq())
	if err != nil {
		t.Fatal(err)
	}
	r := waitProvisioning(t, pc, resp.ProvisioningID, func(r *types.ProvisioningResponse) bool { return r.Details.EffectState == types.EffectStateJudged })
	return r, k, buf.String()
}

func TestProvisioningWorkloadStorageJudgement(t *testing.T) {
	for _, e := range []string{types.EffectImproved, types.EffectNoEffect, types.EffectUnknown} {
		j := &fakeStorageJudge{out: storageOut(e)}
		r, k, _ := runProvisioningWithStorage(t, j, true)
		eff := r.Details.Effect
		if eff.Effect != types.EffectImproved || eff.RollbackStatus != types.RollbackNotRequired || len(k.pvcDeleted) != 0 ||
			!strings.Contains(eff.Reason, "workload_storage_wait_ratio "+e) {
			t.Fatalf("%s: %+v deleted %v", e, eff, k.pvcDeleted)
		}
		if len(j.calls) != 1 || j.calls[0].Operator != "provisioning" || j.calls[0].TraceID != "tr-p" || j.calls[0].Pod != "" || j.calls[0].ActedAt.IsZero() {
			t.Fatalf("%s: input %+v", e, j.calls)
		}
	}
	j := &fakeStorageJudge{out: storageOut(types.EffectDegraded)}
	r, k, line := runProvisioningWithStorage(t, j, true)
	if eff := r.Details.Effect; eff.Effect != types.EffectDegraded || eff.RollbackStatus != string(types.ActionResultRolledBack) || strings.Join(k.pvcDeleted, ",") != "ml/w-input" {
		t.Fatalf("DEGRADED + switch on: %+v deleted %v", eff, k.pvcDeleted)
	}
	if !strings.Contains(line, "effect=DEGRADED") || !strings.Contains(line, "rollback=rolled_back") {
		t.Fatalf("P6 %s", line)
	}
	// 스위치 꺼짐: 판정하지 않음, 기존과 같음
	base, _, _ := runProvisioningWithStorage(t, nil, false)
	j = &fakeStorageJudge{out: storageOut(types.EffectDegraded)}
	r, k, _ = runProvisioningWithStorage(t, j, false)
	if len(j.calls) != 0 || len(k.pvcDeleted) != 0 || r.Details.Effect.Effect != types.EffectImproved || r.Details.Effect.Reason != base.Details.Effect.Reason || r.Details.Effect.Report != nil {
		t.Fatalf("switch off: %+v calls %d", r.Details.Effect, len(j.calls))
	}
}
