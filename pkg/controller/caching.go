package controller

// v2.13 item 7: caching = "KETI-local cache PVC copy only".
//
// A cache is created by copying the source claim into a NEW cache claim on the target tier:
//   - cache claim name = types.BuildPVCName(<workload>, cache) = "<workload>-cache" (no workload => "<source_pvc>-cache"),
//     size = the source claim's requested size (or cache_size when it is >= that), StorageClass = the tier mapping
//     (provisioning.tier_storage_classes, NVME -> storage-nvme). An existing claim with that name is never overwritten.
//   - a copy pod (bundled image, default python:3.11-slim) mounts the source read-only and the cache read-write, copies
//     every regular file, then re-reads the cache side and compares a manifest (relative path, size, sha256 per file).
//     It prints one JSON result (files, bytes, copy/verify seconds, both manifest sha256s, mismatches).
//   - the cache claim is NOT mounted into the running workload (that needs a pod restart or migration), so the workload's
//     read throughput cannot change because of this action and is not judged (details.workload_effect).
//
// Effect (basis cache_copy_verified, higher_is_better, 0/1): before = 0 (no cache copy of the source on the target tier),
//   IMPROVED  = copy completed and the cache side re-read equals the source manifest (after = 1); status active.
//   NO_EFFECT = copy completed but the cache side differs on re-read (after = 0, measured); status failed — no usable cache.
//   DEGRADED  = not from the copy itself (the action only adds a new claim). v2.13 bundle 1: with CACHING_ROLLBACK_ENABLED=true
//               the workload storage judgement (workload_storage_effect.go: trace snapshots' storage_wait_ratio before/after the
//               copy, report rule) is added and its DEGRADED becomes the effect (e.g. the copy pod's reads slowed the workload).
//   UNKNOWN   = preconditions not met (nothing copied) or the copy pod failed / its result was unreadable; status failed.
//
// Not measured and therefore not reported as numbers: cache hits/requests, hit ratio, cache read/write throughput, IOPS,
// latency and "estimated savings" (stats.hit_stats / metrics.hit_stats say so).

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"ai-storage-orchestrator/pkg/config"
	"ai-storage-orchestrator/pkg/gluesys"
	"ai-storage-orchestrator/pkg/types"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	cachingEffectBasis = "cache_copy_verified"
	// CacheHitStatsNotMeasured is reported instead of hit/request numbers.
	CacheHitStatsNotMeasured = "not measured: no cache hit/request telemetry (the cache claim is not mounted into the workload and the storage backend exposes no stats read-back)"
	cacheWorkloadMountText   = "not mounted: the cache claim is not mounted into the running workload (that needs a pod restart or migration); the workload still reads the source claim"
	// CacheWorkloadEffectNotJudged is details.workload_effect and the [P6] caching workload_effect field.
	CacheWorkloadEffectNotJudged = "not_judged: cache not mounted into the workload, so its read-throughput effect is not measurable"
	defaultCacheCopyTimeout      = 30 * time.Minute
)

// WorkCapsPlanner 는 복사 파드에 걸릴 이동 작업 상한 기록이다(pkg/k8s.CacheCopier; v2.13 bundle 3 item 5).
// 상한이 꺼져 있으면 nil.
type WorkCapsPlanner interface {
	PlanWorkCaps(spec types.CacheCopySpec) *types.WorkCapsRecord
}

// CacheCopyRunner reads claims and runs the copy pod (pkg/k8s.CacheCopier).
type CacheCopyRunner interface {
	// GetClaim returns the claim (exists=false when NotFound).
	GetClaim(ctx context.Context, namespace, name string) (*types.CacheSourceClaim, bool, error)
	StorageClassExists(ctx context.Context, name string) (bool, error)
	// PodNode returns the node a pod runs on.
	PodNode(ctx context.Context, namespace, pod string) (string, error)
	CreateCacheClaim(ctx context.Context, namespace, name, size, storageClass string, labels, annotations map[string]string) error
	// RunCopy runs the copy pod to completion and returns its measured JSON result (blocking).
	RunCopy(ctx context.Context, spec types.CacheCopySpec) (*types.CacheCopyResult, error)
	DeleteClaim(ctx context.Context, namespace, name string) error
}

// CachingController manages KETI-local cache claim copies for AI workloads.
type CachingController struct {
	k8sClient     K8sClientInterface
	gluesysClient gluesys.Integration
	caches        map[string]*CacheJob
	cachesMux     sync.RWMutex
	metrics       *types.CachingMetrics

	copier      CacheCopyRunner
	tierSC      map[string]string
	copyTimeout time.Duration
	// v2.13 bundle 1: DEGRADED 판정 뒤 이 작업이 만든 cache claim 을 지우는지(CACHING_ROLLBACK_ENABLED, 기본 꺼짐).
	rollbackEnabled bool
	// v2.13 bundle 1: 워크로드 스토리지 판정기(workload_storage_effect.go). 롤백 스위치가 켜졌을 때만 쓴다.
	storageJudge WorkloadStorageEffectJudge
}

// SetWorkloadStorageEffectJudge 는 워크로드 스토리지 판정기(trace 스냅샷 storage_wait_ratio)를 연결한다.
func (cc *CachingController) SetWorkloadStorageEffectJudge(j WorkloadStorageEffectJudge) {
	cc.cachesMux.Lock()
	cc.storageJudge = j
	cc.cachesMux.Unlock()
}

// judgeCacheWorkloadStorage 는 롤백 스위치가 켜져 있고 판정기가 있으면, 복사 시작(actedAt) 전후 워크로드 storage_wait_ratio 를
// 보고서 규칙으로 판정해 eff 에 합친다(DEGRADED 면 effect=DEGRADED). 복사 파드는 표본에서 뺀다. 스위치 꺼짐이면 아무것도 안 한다.
func (cc *CachingController) judgeCacheWorkloadStorage(job *CacheJob, eff *types.OperatorEffectV1, actedAt time.Time, copyPod string) {
	cc.cachesMux.Lock()
	on, judge := cc.rollbackEnabled, cc.storageJudge
	if on && judge != nil {
		job.Details.EffectState = types.EffectStatePending
	}
	cc.cachesMux.Unlock()
	if !on || judge == nil {
		return
	}
	req := job.Request
	pod := ""
	if p := strings.TrimSpace(req.WorkloadPod); p != "" {
		pod = req.SourceNamespace + "/" + p
	}
	se := judge.JudgeWorkloadStorage(job.ctx, WorkloadStorageEffectInput{Operator: "caching", TraceID: strings.TrimSpace(req.TraceID), Pod: pod,
		ExcludePods: []string{req.SourceNamespace + "/" + copyPod}, ActedAt: actedAt})
	applyWorkloadStorageEffect(eff, se)
}

// SetRollbackEnabled 는 DEGRADED 판정 뒤 롤백 스위치다(CACHING_ROLLBACK_ENABLED).
func (cc *CachingController) SetRollbackEnabled(on bool) {
	cc.cachesMux.Lock()
	cc.rollbackEnabled = on
	cc.cachesMux.Unlock()
}

// decideCacheRollback 은 판정에 롤백 여부를 기록하고, DEGRADED + 스위치 켜짐이면 이 작업이 만든 cache claim 을
// 쓰는 파드가 없을 때만 지운다(이전 상태 = cache claim 없음). 쓰는 파드가 있거나 확인할 수 없으면 skipped + 사유.
// 복사 판정 자체는 DEGRADED 를 내지 않고, 스위치가 켜졌을 때 덧붙는 워크로드 스토리지 판정(judgeCacheWorkloadStorage)이 낸다.
func (cc *CachingController) decideCacheRollback(job *CacheJob, eff *types.OperatorEffectV1) {
	cc.cachesMux.RLock()
	on, copier, created, claim := cc.rollbackEnabled, cc.copier, job.createdClaim, job.Details.CacheClaim
	cc.cachesMux.RUnlock()
	if !beginRollback(eff, on, CachingRollbackSwitch) {
		return
	}
	if !created || copier == nil {
		setRollback(eff, types.ActionResultRollbackSkipped, "this job holds no cache claim it created (nothing to delete)")
		return
	}
	users, _ := copier.(ClaimUsersReader)
	ns, name, _ := strings.Cut(claim, "/")
	deleteUnusedClaim(eff, users, ns, name, "cache claim", func(context.Context) error {
		deleted, _, err := cc.deleteCreatedClaim(job)
		if err == nil && !deleted {
			return fmt.Errorf("claim was not deleted")
		}
		return err
	})
}

// CacheJob represents an active cache
type CacheJob struct {
	ID        string
	Request   *types.CachingRequest
	Status    types.CachingStatus
	Details   *types.CacheDetails
	CreatedAt time.Time
	ctx       context.Context
	cancel    context.CancelFunc
	// createdClaim is true while the cache claim this job created exists (deleted on evict/delete).
	createdClaim bool
}

// NewCachingController creates a new caching controller.
// gluesysClient can be nil; in that case, all Gluesys-related operations become no-ops.
// Without SetCacheCopier every cache fails with a reason (nothing is copied).
func NewCachingController(k8sClient K8sClientInterface, gluesysClient gluesys.Integration) *CachingController {
	return &CachingController{
		k8sClient:     k8sClient,
		gluesysClient: gluesysClient,
		caches:        make(map[string]*CacheJob),
		metrics:       &types.CachingMetrics{HitStats: CacheHitStatsNotMeasured},
		copyTimeout:   defaultCacheCopyTimeout,
	}
}

// SetCacheCopier wires the claim reader / copy pod runner and the tier -> StorageClass mapping.
func (cc *CachingController) SetCacheCopier(r CacheCopyRunner, tierStorageClasses map[string]string, timeout time.Duration) {
	m := make(map[string]string, len(tierStorageClasses))
	for k, v := range tierStorageClasses {
		m[strings.ToUpper(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	cc.cachesMux.Lock()
	defer cc.cachesMux.Unlock()
	cc.copier, cc.tierSC = r, m
	if timeout > 0 {
		cc.copyTimeout = timeout
	}
}

// cacheWorkloadName is the name the cache claim is built from.
func cacheWorkloadName(req *types.CachingRequest) string {
	if w := strings.TrimSpace(req.WorkloadName); w != "" {
		return w
	}
	return strings.TrimSpace(req.SourcePVC)
}

// CreateCache creates a new cache (copy of the source claim) in the background.
func (cc *CachingController) CreateCache(req *types.CachingRequest) (*types.CachingResponse, error) {
	if err := cc.validateRequest(req); err != nil {
		return nil, fmt.Errorf("validation failed: %w", err)
	}
	cacheID := fmt.Sprintf("cache-%s", uuid.New().String()[:8])
	ctx, cancel := context.WithCancel(context.Background())
	cachePolicy := req.CachePolicy
	if cachePolicy == "" {
		cachePolicy = types.PolicyLRU
	}
	sourcePath := req.SourcePath
	if sourcePath == "" {
		sourcePath = "/"
	}
	workload := cacheWorkloadName(req)
	pod := ""
	if strings.TrimSpace(req.WorkloadPod) != "" {
		pod = req.SourceNamespace + "/" + strings.TrimSpace(req.WorkloadPod)
	}
	now := time.Now()
	job := &CacheJob{
		ID:        cacheID,
		Request:   req,
		Status:    types.CachingStatusPending,
		CreatedAt: now,
		ctx:       ctx,
		cancel:    cancel,
		Details: &types.CacheDetails{
			CreatedAt:       now,
			SourcePVC:       req.SourcePVC,
			SourceNamespace: req.SourceNamespace,
			SourcePath:      sourcePath,
			TargetTier:      req.TargetTier,
			CachePolicy:     cachePolicy,
			TTLSeconds:      req.TTLSeconds,
			Priority:        req.Priority,
			WorkloadName:    workload,
			WorkloadPod:     pod,
			CacheClaim:      req.SourceNamespace + "/" + types.BuildPVCName(workload, types.PVCRoleCache),
			WorkloadMount:   cacheWorkloadMountText,
			WorkloadEffect:  CacheWorkloadEffectNotJudged,
			EffectState:     types.EffectStatePending,
			Stats:           &types.CacheStats{HitStats: CacheHitStatsNotMeasured},
		},
	}
	if req.Prefetch {
		log.Printf("cache %s: prefetch=true is ignored — every cache is a copy of the source claim", cacheID)
	}

	cc.cachesMux.Lock()
	cc.caches[cacheID] = job
	cc.metrics.TotalCaches++
	cc.metrics.ActiveCaches++
	cc.updateTierCount(req.TargetTier, 1)
	cc.cachesMux.Unlock()

	// Best-effort: 워크로드/데이터셋 정보만 MantaFS에 전달 (캐시 제어는 MantaFS가 담당)
	cc.notifyMantaPrepareDataset(job)
	cc.notifyMantaReportDatasetUsage(job)

	snapshot := cloneCacheDetails(job.Details)
	go cc.runCacheJob(job)

	log.Printf("Cache %s created for %s/%s -> claim %s (tier %s)", cacheID, req.SourceNamespace, req.SourcePVC, job.Details.CacheClaim, req.TargetTier)
	return &types.CachingResponse{
		CacheID: cacheID,
		Status:  types.CachingStatusPending,
		Message: "Cache creation initiated (copy of the source claim into the cache claim)",
		Details: snapshot,
	}, nil
}

// cloneCacheDetails returns a deep copy of d so callers outside the lock
// cannot race with background goroutines that mutate it.
func cloneCacheDetails(d *types.CacheDetails) *types.CacheDetails {
	if d == nil {
		return nil
	}
	c := *d
	if d.UpdatedAt != nil {
		t := *d.UpdatedAt
		c.UpdatedAt = &t
	}
	if d.Stats != nil {
		s := *d.Stats
		if d.Stats.LastEvictionTime != nil {
			t := *d.Stats.LastEvictionTime
			s.LastEvictionTime = &t
		}
		c.Stats = &s
	}
	if d.Copy != nil {
		cp := *d.Copy
		cp.MismatchExamples = append([]string(nil), d.Copy.MismatchExamples...)
		c.Copy = &cp
	}
	c.Effect = d.Effect.Clone()
	c.WorkCaps = d.WorkCaps.Clone()
	return &c
}

// GetCache returns the status of a cache
func (cc *CachingController) GetCache(cacheID string) (*types.CachingResponse, error) {
	cc.cachesMux.RLock()
	job, exists := cc.caches[cacheID]
	var details *types.CacheDetails
	var status types.CachingStatus
	var id string
	if exists {
		details = cloneCacheDetails(job.Details)
		status = job.Status
		id = job.ID
	}
	cc.cachesMux.RUnlock()

	if !exists {
		return nil, fmt.Errorf("cache %s not found", cacheID)
	}
	msg := cc.getStatusMessage(status)
	if details != nil && details.ErrorMessage != "" {
		msg += ": " + details.ErrorMessage
	}
	return &types.CachingResponse{CacheID: id, Status: status, Message: msg, Details: details}, nil
}

// deleteCreatedClaim deletes the cache claim this job created (if any). It reports the verified bytes that were held in it.
func (cc *CachingController) deleteCreatedClaim(job *CacheJob) (bool, int64, error) {
	cc.cachesMux.Lock()
	copier, created := cc.copier, job.createdClaim
	claim := job.Details.CacheClaim
	held := int64(0)
	if job.Details.Stats != nil {
		held = job.Details.Stats.CachedDataBytes
	}
	cc.cachesMux.Unlock()
	if !created || copier == nil {
		return false, 0, nil
	}
	ns, name, _ := strings.Cut(claim, "/")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := copier.DeleteClaim(ctx, ns, name); err != nil {
		return false, 0, err
	}
	cc.cachesMux.Lock()
	job.createdClaim = false
	cc.cachesMux.Unlock()
	return true, held, nil
}

// DeleteCache deletes a cache (and the cache claim this job created).
func (cc *CachingController) DeleteCache(cacheID string) error {
	cc.cachesMux.RLock()
	job, exists := cc.caches[cacheID]
	cc.cachesMux.RUnlock()
	if !exists {
		return fmt.Errorf("cache %s not found", cacheID)
	}
	if job.cancel != nil {
		job.cancel()
	}
	if deleted, _, err := cc.deleteCreatedClaim(job); err != nil {
		log.Printf("Cache %s: delete cache claim %s: %v (claim left in place)", cacheID, job.Details.CacheClaim, err)
	} else if deleted {
		log.Printf("Cache %s: cache claim %s deleted", cacheID, job.Details.CacheClaim)
	}

	cc.cachesMux.Lock()
	if job.Status != types.CachingStatusFailed && job.Status != types.CachingStatusInactive {
		cc.metrics.ActiveCaches--
	}
	cc.updateTierCount(job.Request.TargetTier, -1)
	job.Status = types.CachingStatusInactive
	delete(cc.caches, cacheID)
	cc.cachesMux.Unlock()

	log.Printf("Cache %s deleted", cacheID)
	return nil
}

// EvictCache evicts cache data: deletes the cache claim (metadata kept).
func (cc *CachingController) EvictCache(cacheID string) error {
	cc.cachesMux.Lock()
	job, exists := cc.caches[cacheID]
	if !exists {
		cc.cachesMux.Unlock()
		return fmt.Errorf("cache %s not found", cacheID)
	}
	job.Status = types.CachingStatusEvicting
	cc.cachesMux.Unlock()

	go cc.performEviction(job)

	log.Printf("Cache %s eviction started", cacheID)
	return nil
}

// performEviction deletes the cache claim this job created. EvictedDataBytes is credited only with the verified bytes the
// deleted claim held (measured by the copy); whether the backing volume is reclaimed depends on the StorageClass
// reclaimPolicy and is not measured here. The storage backend gets a best-effort ReleaseDatasetHint.
func (cc *CachingController) performEviction(job *CacheJob) {
	deleted, held, err := cc.deleteCreatedClaim(job)
	if err != nil {
		cc.cachesMux.Lock()
		job.Status = types.CachingStatusFailed
		job.Details.ErrorMessage = fmt.Sprintf("eviction: delete cache claim %s: %v", job.Details.CacheClaim, err)
		now := time.Now()
		job.Details.UpdatedAt = &now
		cc.cachesMux.Unlock()
		log.Printf("cache %s: FAILED %s", job.ID, job.Details.ErrorMessage)
		return
	}
	cc.cachesMux.Lock()
	now := time.Now()
	if job.Details.Stats != nil {
		if deleted {
			job.Details.Stats.EvictedDataBytes += held
		}
		job.Details.Stats.CachedDataBytes = 0
		job.Details.Stats.LastEvictionTime = &now
	}
	job.Details.CacheSizeBytes = 0
	job.Status = types.CachingStatusInactive
	job.Details.UpdatedAt = &now
	cc.cachesMux.Unlock()

	cc.sendReleaseHint(job)
	log.Printf("Cache %s: eviction complete (cache claim %s deleted=%v, verified bytes held=%d)", job.ID, job.Details.CacheClaim, deleted, held)
}

// WarmupCache is not supported: the cache is the claim copy made at creation. The former warmup copied paths into the
// orchestrator pod's own /tmp, which no workload reads — that is not a cache.
func (cc *CachingController) WarmupCache(req *types.CacheWarmupRequest) error {
	cc.cachesMux.RLock()
	job, exists := cc.caches[req.CacheID]
	claim := ""
	if exists {
		claim = job.Details.CacheClaim
	}
	cc.cachesMux.RUnlock()
	if !exists {
		return fmt.Errorf("cache %s not found", req.CacheID)
	}
	return fmt.Errorf("warmup: not supported — the cache is the copy of the source claim into %s made at creation; copying into the orchestrator pod's local /tmp is not a cache", claim)
}

// GetMetrics returns overall caching metrics (measured copies only; no hit/throughput/savings figures).
func (cc *CachingController) GetMetrics() *types.CachingMetrics {
	cc.cachesMux.RLock()
	defer cc.cachesMux.RUnlock()
	metrics := *cc.metrics
	metrics.TotalCachedBytes = 0
	for _, job := range cc.caches {
		if job.Status == types.CachingStatusActive && job.Details.Stats != nil {
			metrics.TotalCachedBytes += job.Details.Stats.CachedDataBytes
		}
	}
	metrics.HitStats = CacheHitStatsNotMeasured
	return &metrics
}

// runCacheJob creates the cache claim, runs the copy pod and judges the copy.
func (cc *CachingController) runCacheJob(job *CacheJob) {
	cc.cachesMux.Lock()
	job.Status = types.CachingStatusLoading
	copier, tierSC, timeout := cc.copier, cc.tierSC, cc.copyTimeout
	req := job.Request
	cacheClaim := job.Details.CacheClaim
	sourcePath := job.Details.SourcePath
	cc.cachesMux.Unlock()

	ns, src := req.SourceNamespace, req.SourcePVC
	srcID := ns + "/" + src
	_, cacheName, _ := strings.Cut(cacheClaim, "/")
	noCopy := types.OperatorEffectSample{UnavailableReason: "no copy attempted"}
	fail := func(reason string) {
		cc.finishCache(job, types.CachingStatusFailed, cc.unknownCacheEffect(job, noCopy, reason+"; nothing copied"), nil, reason)
	}
	if copier == nil {
		fail("cache copier (kubernetes client) is not configured")
		return
	}
	tier := config.NormalizeTier(string(req.TargetTier))
	if tier == "" {
		fail(fmt.Sprintf("target tier %s has no storage class mapping (only NVME/HDD tiers are mapped); the caller must decide the tier", req.TargetTier))
		return
	}
	sc := tierSC[tier]
	if sc == "" {
		fail(fmt.Sprintf("no StorageClass mapped for tier %s (provisioning.tier_storage_classes)", tier))
		return
	}
	ctx := job.ctx
	claim, ok, err := copier.GetClaim(ctx, ns, src)
	switch {
	case err != nil:
		fail(fmt.Sprintf("source claim %s unreadable: %v", srcID, err))
		return
	case !ok:
		fail(fmt.Sprintf("source claim %s not found", srcID))
		return
	case claim.Phase != "Bound":
		fail(fmt.Sprintf("source claim %s is %s (not Bound)", srcID, orDash(claim.Phase)))
		return
	case strings.TrimSpace(claim.Size) == "":
		fail(fmt.Sprintf("source claim %s has no requested size; no cache size is invented", srcID))
		return
	}
	srcQ, err := resource.ParseQuantity(claim.Size)
	if err != nil {
		fail(fmt.Sprintf("source claim %s requested size %q is not a quantity", srcID, claim.Size))
		return
	}
	size, sizeQ := claim.Size, srcQ
	if cs := strings.TrimSpace(req.CacheSize); cs != "" {
		q, err := resource.ParseQuantity(cs)
		if err != nil {
			fail(fmt.Sprintf("cache_size %q is not a quantity", cs))
			return
		}
		if q.Cmp(srcQ) < 0 {
			fail(fmt.Sprintf("cache_size %s is smaller than the source claim request %s", cs, claim.Size))
			return
		}
		size, sizeQ = cs, q
	}
	if _, exists, err := copier.GetClaim(ctx, ns, cacheName); err != nil {
		fail(fmt.Sprintf("cache claim %s unreadable: %v", cacheClaim, err))
		return
	} else if exists {
		fail(fmt.Sprintf("cache claim %s already exists; it is not overwritten", cacheClaim))
		return
	}
	if ok, err := copier.StorageClassExists(ctx, sc); err != nil {
		fail(fmt.Sprintf("StorageClass %s (tier %s) unreadable: %v", sc, tier, err))
		return
	} else if !ok {
		fail(fmt.Sprintf("StorageClass %s (tier %s) not found", sc, tier))
		return
	}
	node := ""
	if p := strings.TrimSpace(req.WorkloadPod); p != "" {
		if n, err := copier.PodNode(ctx, ns, p); err != nil || n == "" {
			log.Printf("cache %s: workload pod %s/%s node unknown (%v); the copy pod is not pinned", job.ID, ns, p, err)
		} else {
			node = n
		}
	}

	cc.cachesMux.Lock()
	job.Details.CacheStorageClass = sc
	job.Details.CacheSizeBytes = sizeQ.Value()
	cc.cachesMux.Unlock()

	labels := map[string]string{"component": "cache", "cache-id": job.ID, "source-pvc": src, "workload-name": job.Details.WorkloadName}
	annotations := map[string]string{
		"ai-storage/selected-tier":     tier,
		"storage.keti.io/data-role":    "cache",
		"ai-storage.keti/cache-source": srcID,
		"keti.apollo/trace-id":         strings.TrimSpace(req.TraceID),
	}
	if err := copier.CreateCacheClaim(ctx, ns, cacheName, size, sc, labels, annotations); err != nil {
		fail(fmt.Sprintf("create cache claim %s (%s, %s): %v", cacheClaim, size, sc, err))
		return
	}
	cc.cachesMux.Lock()
	job.createdClaim = true
	cc.cachesMux.Unlock()

	before0 := 0.0
	beforeAt := time.Now()
	before := types.OperatorEffectSample{Value: &before0, Unit: "verified cache copy present (1=yes, 0=no)", MeasuredAt: &beforeAt,
		Extra: map[string]interface{}{"source": srcID, "cache_claim": cacheClaim, "cache_claim_created_empty": true}}
	log.Printf("cache %s: copying %s (path %s) -> %s (%s, %s) node=%s", job.ID, srcID, sourcePath, cacheClaim, size, sc, orDash(node))
	spec := types.CacheCopySpec{Namespace: ns, SourcePVC: src, CachePVC: cacheName, SourcePath: sourcePath,
		PodName: cacheCopyPodName(job.ID), Node: node, JobID: job.ID, TraceID: req.TraceID, Timeout: timeout}
	// v2.13 bundle 3 item 5: 복사 파드에 걸릴 CPU·대역폭 상한 기록(꺼져 있으면 nil — 기록 없음).
	var workCaps *types.WorkCapsRecord
	if planner, ok := copier.(WorkCapsPlanner); ok {
		workCaps = planner.PlanWorkCaps(spec)
	}
	cc.cachesMux.Lock()
	job.Details.CopyPod = ns + "/" + spec.PodName
	job.Details.WorkCaps = workCaps
	cc.cachesMux.Unlock()
	actedAt := time.Now()
	res, copyErr := copier.RunCopy(ctx, spec)
	if c, ok, err := copier.GetClaim(context.Background(), ns, cacheName); err == nil && ok {
		cc.cachesMux.Lock()
		job.Details.CacheClaimPhase = c.Phase
		cc.cachesMux.Unlock()
	}
	eff, status := cc.cacheCopyEffect(job, before, res, copyErr, actedAt)
	cc.judgeCacheWorkloadStorage(job, &eff, actedAt, spec.PodName)
	errMsg := ""
	if status == types.CachingStatusFailed {
		errMsg = eff.Reason
	}
	cc.finishCache(job, status, eff, res, errMsg)
}

func cacheCopyPodName(jobID string) string {
	id := strings.ToLower(strings.ReplaceAll(jobID, "_", "-"))
	if len(id) > 40 {
		id = id[:40]
	}
	return "cache-copy-" + strings.TrimPrefix(id, "cache-")
}

func (cc *CachingController) effectBase(job *CacheJob, before, after types.OperatorEffectSample, actedAt time.Time) types.OperatorEffectV1 {
	b, a := before, after
	judged := time.Now()
	eff := types.OperatorEffectV1{Operator: "caching", Basis: cachingEffectBasis, Direction: "higher_is_better", Scale: "binary",
		Before: &b, After: &a, JudgedAt: &judged, Verification: types.VerificationUnverified, TraceID: orDash(strings.TrimSpace(job.Request.TraceID))}
	if !actedAt.IsZero() {
		t := actedAt
		eff.ActedAt = &t
	}
	return eff
}

func (cc *CachingController) unknownCacheEffect(job *CacheJob, before types.OperatorEffectSample, reason string) types.OperatorEffectV1 {
	eff := cc.effectBase(job, before, types.OperatorEffectSample{UnavailableReason: reason}, time.Time{})
	eff.Effect, eff.Reason = types.EffectUnknown, reason
	return eff
}

// cacheCopyEffect classifies a finished copy (see the package comment).
func (cc *CachingController) cacheCopyEffect(job *CacheJob, before types.OperatorEffectSample, res *types.CacheCopyResult, copyErr error, actedAt time.Time) (types.OperatorEffectV1, types.CachingStatus) {
	src := job.Request.SourceNamespace + "/" + job.Request.SourcePVC
	claim := job.Details.CacheClaim
	if copyErr != nil || res == nil {
		why := "copy pod returned no result"
		if copyErr != nil {
			why = copyErr.Error()
		}
		eff := cc.effectBase(job, before, types.OperatorEffectSample{UnavailableReason: "copy not completed: " + why}, actedAt)
		eff.Effect, eff.Reason = types.EffectUnknown, fmt.Sprintf("copy of %s into %s not completed: %s; cache content unverified", src, claim, why)
		return eff, types.CachingStatusFailed
	}
	at := time.Now()
	extra := map[string]interface{}{"files": res.Files, "bytes": res.Bytes, "source_manifest_sha256": res.SourceManifestSHA256,
		"cache_manifest_sha256": res.CacheManifestSHA256, "mismatched_files": res.MismatchedFiles, "verify_method": res.VerifyMethod}
	if res.Files == 0 {
		eff := cc.effectBase(job, before, types.OperatorEffectSample{UnavailableReason: "source has no regular files", Extra: extra}, actedAt)
		eff.Effect, eff.Reason = types.EffectUnknown, fmt.Sprintf("source %s (path %s) has no regular files; nothing was cached", src, job.Details.SourcePath)
		return eff, types.CachingStatusFailed
	}
	ok := res.Verified && res.MismatchedFiles == 0 && res.SourceManifestSHA256 != "" && res.SourceManifestSHA256 == res.CacheManifestSHA256
	v := 0.0
	if ok {
		v = 1
	}
	after := types.OperatorEffectSample{Value: &v, Unit: "verified cache copy present (1=yes, 0=no)", MeasuredAt: &at, Extra: extra}
	eff := cc.effectBase(job, before, after, actedAt)
	eff.Verification = types.VerificationVerified
	g := v
	eff.Gain = &g
	if ok {
		eff.Effect = types.EffectImproved
		eff.Reason = fmt.Sprintf("cache claim %s holds a verified copy of %s: %d files, %d bytes in %.1fs (%.0f B/s); cache manifest sha256 %s equals the source on re-read; workload read throughput not judged (cache not mounted into the workload)",
			claim, src, res.Files, res.Bytes, res.CopySeconds, res.ThroughputBytesPerSec, shortSHA(res.CacheManifestSHA256))
		return eff, types.CachingStatusActive
	}
	ex := ""
	if len(res.MismatchExamples) > 0 {
		ex = " (e.g. " + strings.Join(res.MismatchExamples, ", ") + ")"
	}
	eff.Effect = types.EffectNoEffect
	eff.Reason = fmt.Sprintf("copy of %s into %s finished but the cache side differs on re-read: %d mismatched files%s, source manifest %s vs cache manifest %s; no usable cache",
		src, claim, res.MismatchedFiles, ex, shortSHA(res.SourceManifestSHA256), shortSHA(res.CacheManifestSHA256))
	return eff, types.CachingStatusFailed
}

func shortSHA(s string) string {
	if s == "" {
		return "-"
	}
	if len(s) > 16 {
		return s[:16]
	}
	return s
}

// finishCache records the judged copy and logs the [P6] caching line.
func (cc *CachingController) finishCache(job *CacheJob, status types.CachingStatus, eff types.OperatorEffectV1, res *types.CacheCopyResult, errMsg string) {
	cc.decideCacheRollback(job, &eff)
	if eff.RollbackStatus == string(types.ActionResultRolledBack) && status == types.CachingStatusActive {
		status = types.CachingStatusInactive // cache claim 이 롤백으로 지워졌다
	}
	cc.cachesMux.Lock()
	wasActive := job.Status != types.CachingStatusFailed && job.Status != types.CachingStatusInactive
	job.Status = status
	now := time.Now()
	job.Details.UpdatedAt = &now
	job.Details.ErrorMessage = errMsg
	job.Details.Effect = &eff
	job.Details.EffectState = types.EffectStateJudged
	if res != nil {
		cp := *res
		job.Details.Copy = &cp
		job.Details.SourceSizeBytes = res.Bytes
		if job.Details.Stats != nil {
			job.Details.Stats.LoadedDataBytes += res.Bytes
		}
	}
	if eff.Effect == types.EffectImproved && res != nil {
		if job.Details.Stats != nil {
			job.Details.Stats.CachedDataBytes = res.Bytes
		}
		cc.metrics.VerifiedCopies++
	}
	if (status == types.CachingStatusFailed || status == types.CachingStatusInactive) && wasActive {
		cc.metrics.ActiveCaches--
	}
	extra := cc.p6ExtraLocked(job)
	cc.cachesMux.Unlock()
	log.Printf("trace_id=%s [P6] %s", orDash(eff.TraceID), eff.P6Line(string(status), extra))
}

// p6ExtraLocked is the operator-specific part of the [P6] caching line (caller holds cachesMux).
func (cc *CachingController) p6ExtraLocked(job *CacheJob) string {
	d := job.Details
	files, bytes, secs, bps, sha, node := "-", "-", "-", "-", "-", "-"
	if c := d.Copy; c != nil {
		files, bytes = fmt.Sprint(c.Files), fmt.Sprint(c.Bytes)
		secs, bps = fmt.Sprintf("%.1f", c.CopySeconds), fmt.Sprintf("%.0f", c.ThroughputBytesPerSec)
		sha, node = orDash(c.SourceManifestSHA256), orDash(c.Node)
	}
	tier := config.NormalizeTier(string(d.TargetTier))
	return fmt.Sprintf("source=%s/%s cache=%s tier=%s sc=%s node=%s files=%s bytes=%s copy_seconds=%s throughput_bps=%s manifest_sha256=%s workload_effect=%q caching=%s",
		d.SourceNamespace, d.SourcePVC, orDash(d.CacheClaim), orDash(tier), orDash(d.CacheStorageClass), node, files, bytes, secs, bps, sha, d.WorkloadEffect, job.ID)
}

// MigrateTier migrates cache data to a different storage tier
func (cc *CachingController) MigrateTier(req *types.TierMigrationRequest) error {
	cc.cachesMux.Lock()
	job, exists := cc.caches[req.CacheID]
	if !exists {
		cc.cachesMux.Unlock()
		return fmt.Errorf("cache %s not found", req.CacheID)
	}

	oldTier := job.Request.TargetTier

	// Update tier counts
	cc.updateTierCount(oldTier, -1)
	cc.updateTierCount(req.TargetTier, 1)

	job.Request.TargetTier = req.TargetTier
	job.Details.TargetTier = req.TargetTier
	now := time.Now()
	job.Details.UpdatedAt = &now
	cc.cachesMux.Unlock()

	// Perform tier migration in background
	go cc.performTierMigration(job, oldTier, req.TargetTier)

	log.Printf("Cache %s tier migration started: %s -> %s",
		req.CacheID, oldTier, req.TargetTier)
	return nil
}

// ApplyPolicyDecision applies a decision from the policy engine
// 정책 엔진으로부터 받은 결정을 적용
func (cc *CachingController) ApplyPolicyDecision(decision *types.CachePolicyDecision) error {
	log.Printf("Applying policy decision: action=%s, probability=%.2f, horizon=%s",
		decision.Action, decision.Probability, decision.Horizon)

	switch decision.Action {
	case types.ActionCreateCache:
		// Policy engine decided to create a cache
		// This would be called with additional context from the policy engine
		log.Printf("Policy decision: Create cache (reason: %s)", decision.Reason)
		return nil

	case types.ActionEvictCache:
		if decision.TargetCacheID == "" {
			return fmt.Errorf("target_cache_id required for evict action")
		}
		return cc.EvictCache(decision.TargetCacheID)

	case types.ActionMigrateTier:
		if decision.TargetCacheID == "" || decision.TargetTier == "" {
			return fmt.Errorf("target_cache_id and target_tier required for migrate action")
		}
		return cc.MigrateTier(&types.TierMigrationRequest{
			CacheID:    decision.TargetCacheID,
			TargetTier: decision.TargetTier,
			Reason:     decision.Reason,
		})

	case types.ActionWarmupCache:
		if decision.TargetCacheID == "" {
			return fmt.Errorf("target_cache_id required for warmup action")
		}
		return cc.WarmupCache(&types.CacheWarmupRequest{
			CacheID: decision.TargetCacheID,
			Async:   true,
		})

	case types.ActionNoAction:
		log.Printf("Policy decision: No action needed")
		return nil

	default:
		return fmt.Errorf("unknown action: %s", decision.Action)
	}
}

// ListCaches returns all caches
func (cc *CachingController) ListCaches() []*types.CachingResponse {
	cc.cachesMux.RLock()
	defer cc.cachesMux.RUnlock()

	result := make([]*types.CachingResponse, 0, len(cc.caches))
	for _, job := range cc.caches {
		result = append(result, &types.CachingResponse{
			CacheID: job.ID,
			Status:  job.Status,
			Message: cc.getStatusMessage(job.Status),
			Details: cloneCacheDetails(job.Details),
		})
	}
	return result
}

// performTierMigration records a cache's tier-preference change and notifies the
// storage backend. The orchestrator does NOT relocate data across physical tiers
// itself — with a CSI-backed tiered store that is the storage backend's job; the
// local tier accounting (tier counts + Details.TargetTier) was already applied
// synchronously in MigrateTier.
//
// HONESTY: no *Bytes counter is touched here — no bytes were moved by us, so
// reporting any would be fabrication. The cross-tier data movement is delegated to
// the backend (and is not measured here). (Previously this slept 3s and logged
// "Tier migration completed" as if a move had happened.)
func (cc *CachingController) performTierMigration(job *CacheJob, oldTier, newTier types.StorageTier) {
	log.Printf("Cache %s: recording tier preference %s -> %s (data movement delegated to storage backend)", job.ID, oldTier, newTier)

	select {
	case <-job.ctx.Done():
		return
	default:
	}

	cc.cachesMux.Lock()
	now := time.Now()
	job.Details.UpdatedAt = &now
	cc.cachesMux.Unlock()

	// Best-effort: notify the backend of the new tier preference.
	cc.sendTierChangeHint(job, oldTier, newTier)

	log.Printf("Cache %s: tier preference recorded (%s -> %s); cross-tier data movement delegated to storage backend (not measured here)", job.ID, oldTier, newTier)
}

// validateRequest validates a caching request
func (cc *CachingController) validateRequest(req *types.CachingRequest) error {
	if req.SourcePVC == "" {
		return fmt.Errorf("source_pvc is required")
	}
	if req.SourceNamespace == "" {
		return fmt.Errorf("source_namespace is required")
	}
	if req.TargetTier == "" {
		return fmt.Errorf("target_tier is required")
	}

	// Validate tier
	switch req.TargetTier {
	case types.TierNVMe, types.TierSSD, types.TierHDD, types.TierS3, types.TierAuto:
		// Valid
	default:
		return fmt.Errorf("invalid target_tier: %s (must be nvme, ssd, hdd, s3, or auto)", req.TargetTier)
	}

	// Validate cache policy
	if req.CachePolicy != "" {
		switch req.CachePolicy {
		case types.PolicyLRU, types.PolicyLFU, types.PolicyFIFO, types.PolicyTTL:
			// Valid
		default:
			return fmt.Errorf("invalid cache_policy: %s (must be lru, lfu, fifo, or ttl)", req.CachePolicy)
		}
	}

	return nil
}

// updateTierCount updates the tier count in metrics
func (cc *CachingController) updateTierCount(tier types.StorageTier, delta int64) {
	switch tier {
	case types.TierNVMe:
		cc.metrics.NVMeCacheCount += delta
	case types.TierSSD:
		cc.metrics.SSDCacheCount += delta
	case types.TierHDD:
		cc.metrics.HDDCacheCount += delta
	}
}

// getStatusMessage returns a human-readable status message
func (cc *CachingController) getStatusMessage(status types.CachingStatus) string {
	switch status {
	case types.CachingStatusPending:
		return "Cache creation pending"
	case types.CachingStatusLoading:
		return "Loading data into cache"
	case types.CachingStatusActive:
		return "Cache is active and serving requests"
	case types.CachingStatusEvicting:
		return "Cache is being evicted"
	case types.CachingStatusInactive:
		return "Cache is inactive"
	case types.CachingStatusFailed:
		return "Cache operation failed"
	default:
		return "Unknown status"
	}
}

// buildDatasetContext builds DatasetContext for a cache job.
func (cc *CachingController) buildDatasetContext(job *CacheJob) gluesys.DatasetContext {
	if job == nil || job.Request == nil || job.Details == nil {
		return gluesys.DatasetContext{}
	}
	return gluesys.DatasetContext{
		// 캐싱 워크로드 식별자는 별도 필드가 없으므로 cache ID 를 사용한다.
		WorkloadName: job.ID,
		DatasetName:  job.Request.SourcePVC,
		Namespace:    job.Request.SourceNamespace,
		NodeName:     "", // 캐싱은 노드 비의존적인 글로벌 캐시로 간주
		PVCName:      job.Request.SourcePVC,
		PVName:       "",
	}
}

// buildDatasetUsage builds DatasetUsage for a cache job.
func (cc *CachingController) buildDatasetUsage(job *CacheJob) gluesys.DatasetUsage {
	if job == nil || job.Request == nil {
		return gluesys.DatasetUsage{}
	}
	return gluesys.DatasetUsage{
		TotalBytesRead:    0,
		TotalBytesWritten: 0,
		AccessPattern:     "",
		Note:              "KETI-local cache claim copy (usage counters not measured)",
	}
}

// notifyGluesysPrepareDataset sends a best-effort PrepareDataset hint to Gluesys.
func (cc *CachingController) notifyMantaPrepareDataset(job *CacheJob) {
	if cc.gluesysClient == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		dctx := cc.buildDatasetContext(job)
		if dctx.DatasetName == "" {
			return
		}
		if err := cc.gluesysClient.PrepareDataset(ctx, dctx); err != nil {
			log.Printf("gluesys PrepareDataset error (cache %s): %v", job.ID, err)
		}
	}()
}

// notifyGluesysReportDatasetUsage sends a best-effort ReportDatasetUsage to Gluesys.
func (cc *CachingController) notifyMantaReportDatasetUsage(job *CacheJob) {
	if cc.gluesysClient == nil || job == nil || job.Request == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		dctx := cc.buildDatasetContext(job)
		if dctx.DatasetName == "" {
			return
		}
		usage := cc.buildDatasetUsage(job)
		if err := cc.gluesysClient.ReportDatasetUsage(ctx, dctx, usage); err != nil {
			log.Printf("gluesys ReportDatasetUsage error (cache %s): %v", job.ID, err)
		}
	}()
}

// sendReleaseHint synchronously sends a best-effort ReleaseDatasetHint to the
// storage backend (the real owner of tiered-cache eviction). It is called from the
// already-background performEviction goroutine, so a synchronous call here keeps
// the eviction result deterministic without blocking any request handler.
func (cc *CachingController) sendReleaseHint(job *CacheJob) {
	if cc.gluesysClient == nil {
		return
	}
	dctx := cc.buildDatasetContext(job)
	if dctx.DatasetName == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := cc.gluesysClient.ReleaseDatasetHint(ctx, dctx); err != nil {
		log.Printf("gluesys ReleaseDatasetHint error (cache %s): %v", job.ID, err)
	}
}

// sendTierChangeHint synchronously notifies the storage backend of a cache's new
// tier preference. The Integration interface has no tier-specific verb, so we reuse
// ReportDatasetUsage with an explicit note: the actual cross-tier data movement is
// the backend's responsibility (not performed/measured by the orchestrator). Called
// from the already-background performTierMigration goroutine.
func (cc *CachingController) sendTierChangeHint(job *CacheJob, oldTier, newTier types.StorageTier) {
	if cc.gluesysClient == nil {
		return
	}
	dctx := cc.buildDatasetContext(job)
	if dctx.DatasetName == "" {
		return
	}
	usage := cc.buildDatasetUsage(job)
	usage.Note = fmt.Sprintf("tier preference changed %s -> %s; cross-tier data movement is the storage backend's responsibility (not performed/measured by orchestrator)", oldTier, newTier)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := cc.gluesysClient.ReportDatasetUsage(ctx, dctx, usage); err != nil {
		log.Printf("gluesys ReportDatasetUsage error (cache %s): %v", job.ID, err)
	}
}
