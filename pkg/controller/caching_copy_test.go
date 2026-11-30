package controller

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// fakeCacheCopier 는 claim 조회·생성·복사 파드 실행을 기록하는 가짜 CacheCopyRunner 다.
type fakeCacheCopier struct {
	mu        sync.Mutex
	claims    map[string]*types.CacheSourceClaim // ns/name
	scs       map[string]bool
	podNodes  map[string]string
	result    *types.CacheCopyResult
	copyErr   error
	created   []string
	createdSz []string
	createdSC []string
	createdLb []map[string]string
	specs     []types.CacheCopySpec
	deleted   []string
}

func newFakeCopier() *fakeCacheCopier {
	return &fakeCacheCopier{
		claims: map[string]*types.CacheSourceClaim{
			"wl/trainer-input": {Namespace: "wl", Name: "trainer-input", Phase: "Bound", StorageClass: "storage-hdd", Size: "2Gi", AccessModes: []string{"ReadWriteOnce"}},
		},
		scs:      map[string]bool{"storage-nvme": true, "storage-hdd": true},
		podNodes: map[string]string{"wl/trainer-0": "worker-2"},
		result: &types.CacheCopyResult{Files: 40, Bytes: 209715200, CopySeconds: 4, VerifySeconds: 2, ThroughputBytesPerSec: 52428800,
			SourceManifestSHA256: "abc123", CacheManifestSHA256: "abc123", Verified: true, VerifyMethod: "re-read", Image: "python:3.11-slim", Node: "worker-2"},
	}
}

func (f *fakeCacheCopier) GetClaim(_ context.Context, ns, name string) (*types.CacheSourceClaim, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.claims[ns+"/"+name]
	if !ok {
		return nil, false, nil
	}
	cp := *c
	return &cp, true, nil
}

func (f *fakeCacheCopier) StorageClassExists(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.scs[name], nil
}

func (f *fakeCacheCopier) PodNode(_ context.Context, ns, pod string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.podNodes[ns+"/"+pod]
	if !ok {
		return "", errors.New("pod not found")
	}
	return n, nil
}

func (f *fakeCacheCopier) CreateCacheClaim(_ context.Context, ns, name, size, sc string, labels, _ map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created, f.createdSz, f.createdSC, f.createdLb = append(f.created, ns+"/"+name), append(f.createdSz, size), append(f.createdSC, sc), append(f.createdLb, labels)
	f.claims[ns+"/"+name] = &types.CacheSourceClaim{Namespace: ns, Name: name, Phase: "Pending", StorageClass: sc, Size: size}
	return nil
}

func (f *fakeCacheCopier) RunCopy(_ context.Context, spec types.CacheCopySpec) (*types.CacheCopyResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.specs = append(f.specs, spec)
	if c, ok := f.claims[spec.Namespace+"/"+spec.CachePVC]; ok {
		c.Phase = "Bound" // WaitForFirstConsumer: bound once the copy pod is scheduled
	}
	if f.copyErr != nil {
		return nil, f.copyErr
	}
	r := *f.result
	return &r, nil
}

func (f *fakeCacheCopier) DeleteClaim(_ context.Context, ns, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, ns+"/"+name)
	delete(f.claims, ns+"/"+name)
	return nil
}

func newCopyController(f *fakeCacheCopier) *CachingController {
	cc := NewCachingController(nil, nil)
	cc.SetCacheCopier(f, map[string]string{"NVME": "storage-nvme", "HDD": "storage-hdd"}, time.Minute)
	return cc
}

func copyRequest() *types.CachingRequest {
	return &types.CachingRequest{SourcePVC: "trainer-input", SourceNamespace: "wl", TargetTier: types.TierNVMe,
		WorkloadName: "trainer", WorkloadPod: "trainer-0", TraceID: "tr-9", Reason: "measured-slow-tier-reads"}
}

func waitCacheTerminal(t *testing.T, cc *CachingController, id string) *types.CachingResponse {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, err := cc.GetCache(id)
		if err != nil {
			t.Fatal(err)
		}
		if r.Details != nil && r.Details.EffectState == types.EffectStateJudged {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	r, _ := cc.GetCache(id)
	t.Fatalf("cache %s not judged: %+v", id, r)
	return nil
}

func p6CachingLine(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "[P6] caching result ") {
			return l
		}
	}
	return ""
}

// 검증된 복사 = 실제 동작 결과: cache claim(<workload>-cache, 원본 요청 크기, NVME 매핑 SC)을 만들고, 원본 RO + cache RW 복사
// 파드를 워크로드 노드에서 돌려 측정 결과(파일·바이트·manifest)를 기록한다. 효과 IMPROVED(basis cache_copy_verified 0→1),
// 워크로드 수준 효과는 판정하지 않는다(cache 를 워크로드에 마운트하지 않음).
func TestCachingCopyVerified(t *testing.T) {
	buf := captureLog(t)
	f := newFakeCopier()
	cc := newCopyController(f)
	resp, err := cc.CreateCache(copyRequest())
	if err != nil {
		t.Fatal(err)
	}
	got := waitCacheTerminal(t, cc, resp.CacheID)
	d := got.Details
	if got.Status != types.CachingStatusActive {
		t.Fatalf("status %s (%s)", got.Status, d.ErrorMessage)
	}
	if len(f.created) != 1 || f.created[0] != "wl/trainer-cache" || f.createdSz[0] != "2Gi" || f.createdSC[0] != "storage-nvme" {
		t.Fatalf("cache claim created=%v size=%v sc=%v", f.created, f.createdSz, f.createdSC)
	}
	if f.createdLb[0]["component"] != "cache" || f.createdLb[0]["cache-id"] != resp.CacheID {
		t.Fatalf("cache claim labels %v", f.createdLb[0])
	}
	if len(f.specs) != 1 || f.specs[0].SourcePVC != "trainer-input" || f.specs[0].CachePVC != "trainer-cache" || f.specs[0].Node != "worker-2" ||
		f.specs[0].SourcePath != "/" || f.specs[0].Namespace != "wl" {
		t.Fatalf("copy spec %+v", f.specs)
	}
	if d.CacheClaim != "wl/trainer-cache" || d.CacheStorageClass != "storage-nvme" || d.Copy == nil || d.Copy.Bytes != 209715200 || d.Copy.Files != 40 {
		t.Fatalf("details %+v copy %+v", d, d.Copy)
	}
	if d.CacheClaimPhase != "Bound" {
		t.Fatalf("cache claim phase %q", d.CacheClaimPhase)
	}
	if d.Stats == nil || d.Stats.CachedDataBytes != 209715200 || d.Stats.LoadedDataBytes != 209715200 || !strings.HasPrefix(d.Stats.HitStats, "not measured") {
		t.Fatalf("stats %+v", d.Stats)
	}
	if !strings.HasPrefix(d.WorkloadEffect, "not_judged: cache not mounted into the workload") || !strings.Contains(d.WorkloadMount, "not mounted") {
		t.Fatalf("workload effect/mount %q / %q", d.WorkloadEffect, d.WorkloadMount)
	}
	e := d.Effect
	if e == nil || e.Effect != types.EffectImproved || e.Basis != "cache_copy_verified" || e.Verification != types.VerificationVerified ||
		*e.Before.Value != 0 || *e.After.Value != 1 || e.TraceID != "tr-9" {
		t.Fatalf("effect %+v", e)
	}
	line := p6CachingLine(buf.String())
	for _, want := range []string{"trace_id=tr-9 [P6] caching result status=active effect=IMPROVED basis=cache_copy_verified before=0.0 after=1.0 verification=verified",
		"source=wl/trainer-input ", "cache=wl/trainer-cache ", "files=40 ", "bytes=209715200 ", "manifest_sha256=abc123 ",
		`workload_effect="not_judged: cache not mounted into the workload`, "caching=" + resp.CacheID + " ", `reason="`} {
		if !strings.Contains(line, want) {
			t.Fatalf("P6 line missing %q:\n%s", want, line)
		}
	}
	m := cc.GetMetrics()
	if m.TotalCachedBytes != 209715200 || m.VerifiedCopies != 1 || !strings.HasPrefix(m.HitStats, "not measured") {
		t.Fatalf("metrics %+v", m)
	}
}

// 복사는 끝났지만 cache 쪽 재읽기 manifest 가 원본과 다르면: status=failed, effect=NO_EFFECT(측정됨 — 쓸 수 있는 cache 를 만들지 못함).
func TestCachingCopyChecksumMismatchIsFailedNoEffect(t *testing.T) {
	buf := captureLog(t)
	f := newFakeCopier()
	f.result.Verified, f.result.CacheManifestSHA256, f.result.MismatchedFiles, f.result.MismatchExamples = false, "def456", 1, []string{"shard-07.bin"}
	cc := newCopyController(f)
	resp, err := cc.CreateCache(copyRequest())
	if err != nil {
		t.Fatal(err)
	}
	got := waitCacheTerminal(t, cc, resp.CacheID)
	if got.Status != types.CachingStatusFailed || got.Details.Effect.Effect != types.EffectNoEffect || got.Details.Effect.Verification != types.VerificationVerified {
		t.Fatalf("status %s effect %+v", got.Status, got.Details.Effect)
	}
	if !strings.Contains(got.Details.Effect.Reason, "shard-07.bin") || got.Details.Stats.CachedDataBytes != 0 {
		t.Fatalf("reason %q cached %d", got.Details.Effect.Reason, got.Details.Stats.CachedDataBytes)
	}
	if l := p6CachingLine(buf.String()); !strings.Contains(l, "status=failed effect=NO_EFFECT") {
		t.Fatalf("P6 %s", l)
	}
}

// 복사 파드 실패 → status=failed, effect=UNKNOWN + 사유(값을 만들지 않는다).
func TestCachingCopyPodErrorIsUnknown(t *testing.T) {
	f := newFakeCopier()
	f.copyErr = errors.New("copy pod wl/cache-copy-x terminated exit=1")
	cc := newCopyController(f)
	resp, _ := cc.CreateCache(copyRequest())
	got := waitCacheTerminal(t, cc, resp.CacheID)
	if got.Status != types.CachingStatusFailed || got.Details.Effect.Effect != types.EffectUnknown ||
		!strings.Contains(got.Details.Effect.Reason, "exit=1") || got.Details.Effect.After.Value != nil {
		t.Fatalf("status %s effect %+v", got.Status, got.Details.Effect)
	}
}

// 사전조건(원본 claim·대상 SC·tier·기존 cache claim)이 맞지 않으면 아무것도 만들지 않고 failed + UNKNOWN 사유.
func TestCachingCopyPreconditions(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(f *fakeCacheCopier, r *types.CachingRequest)
		want   string
	}{
		{"source missing", func(f *fakeCacheCopier, r *types.CachingRequest) { r.SourcePVC = "nope" }, "source claim wl/nope not found"},
		{"source not bound", func(f *fakeCacheCopier, r *types.CachingRequest) { f.claims["wl/trainer-input"].Phase = "Pending" }, "is Pending (not Bound)"},
		{"no size", func(f *fakeCacheCopier, r *types.CachingRequest) { f.claims["wl/trainer-input"].Size = "" }, "no requested size"},
		{"sc missing", func(f *fakeCacheCopier, r *types.CachingRequest) { delete(f.scs, "storage-nvme") }, "StorageClass storage-nvme (tier NVME) not found"},
		{"tier auto", func(f *fakeCacheCopier, r *types.CachingRequest) { r.TargetTier = types.TierAuto }, "target tier auto"},
		{"cache exists", func(f *fakeCacheCopier, r *types.CachingRequest) {
			f.claims["wl/trainer-cache"] = &types.CacheSourceClaim{Namespace: "wl", Name: "trainer-cache", Phase: "Bound"}
		}, "cache claim wl/trainer-cache already exists"},
		{"cache smaller than source", func(f *fakeCacheCopier, r *types.CachingRequest) { r.CacheSize = "1Gi" }, "smaller than the source claim request"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeCopier()
			req := copyRequest()
			c.mutate(f, req)
			cc := newCopyController(f)
			resp, err := cc.CreateCache(req)
			if err != nil {
				t.Fatal(err)
			}
			got := waitCacheTerminal(t, cc, resp.CacheID)
			if got.Status != types.CachingStatusFailed || got.Details.Effect.Effect != types.EffectUnknown || !strings.Contains(got.Details.ErrorMessage, c.want) {
				t.Fatalf("status %s err %q effect %+v", got.Status, got.Details.ErrorMessage, got.Details.Effect)
			}
			if len(f.specs) != 0 {
				t.Fatalf("copy pod ran: %+v", f.specs)
			}
			if c.name != "cache exists" && len(f.created) != 0 {
				t.Fatalf("claim created: %v", f.created)
			}
		})
	}
}

// 이름 규칙: workload 가 없으면 "<source_pvc>-cache", cache_size 가 원본 이상이면 그 크기.
func TestCachingCopyNamingAndSize(t *testing.T) {
	f := newFakeCopier()
	req := copyRequest()
	req.WorkloadName, req.WorkloadPod, req.CacheSize = "", "", "3Gi"
	cc := newCopyController(f)
	resp, _ := cc.CreateCache(req)
	got := waitCacheTerminal(t, cc, resp.CacheID)
	if got.Status != types.CachingStatusActive || f.created[0] != "wl/trainer-input-cache" || f.createdSz[0] != "3Gi" || f.specs[0].Node != "" {
		t.Fatalf("status %s created %v size %v node %q", got.Status, f.created, f.createdSz, f.specs[0].Node)
	}
}

// 이 작업이 만든 cache claim 은 삭제·eviction 때 지운다(검증된 바이트만 evicted 로 센다).
func TestCachingDeleteAndEvictRemoveTheCacheClaim(t *testing.T) {
	f := newFakeCopier()
	cc := newCopyController(f)
	resp, _ := cc.CreateCache(copyRequest())
	waitCacheTerminal(t, cc, resp.CacheID)
	if err := cc.EvictCache(resp.CacheID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r, _ := cc.GetCache(resp.CacheID); r.Status == types.CachingStatusInactive {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	r, _ := cc.GetCache(resp.CacheID)
	if r.Status != types.CachingStatusInactive || r.Details.Stats.EvictedDataBytes != 209715200 || r.Details.Stats.CachedDataBytes != 0 {
		t.Fatalf("evicted %+v stats %+v", r.Status, r.Details.Stats)
	}
	f.mu.Lock()
	deleted := append([]string(nil), f.deleted...)
	f.mu.Unlock()
	if len(deleted) != 1 || deleted[0] != "wl/trainer-cache" {
		t.Fatalf("deleted %v", deleted)
	}
	if err := cc.DeleteCache(resp.CacheID); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deleted) != 1 {
		t.Fatalf("claim deleted twice: %v", f.deleted)
	}
}

// 오케스트레이터 파드 로컬 /tmp 로의 warmup 은 cache 가 아니다 — 거부한다.
func TestCachingWarmupIntoOrchestratorTmpIsRejected(t *testing.T) {
	f := newFakeCopier()
	cc := newCopyController(f)
	resp, _ := cc.CreateCache(copyRequest())
	waitCacheTerminal(t, cc, resp.CacheID)
	err := cc.WarmupCache(&types.CacheWarmupRequest{CacheID: resp.CacheID, Paths: []string{"/data/x"}})
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("warmup err %v", err)
	}
}

// copier 가 연결되지 않으면 failed + UNKNOWN(복사하지 않았다).
func TestCachingWithoutCopierFails(t *testing.T) {
	cc := NewCachingController(nil, nil)
	resp, err := cc.CreateCache(copyRequest())
	if err != nil {
		t.Fatal(err)
	}
	got := waitCacheTerminal(t, cc, resp.CacheID)
	if got.Status != types.CachingStatusFailed || got.Details.Effect.Effect != types.EffectUnknown || !strings.Contains(got.Details.ErrorMessage, "not configured") {
		t.Fatalf("%s %q", got.Status, got.Details.ErrorMessage)
	}
}
