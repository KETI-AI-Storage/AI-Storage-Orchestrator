package controller

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"ai-storage-orchestrator/pkg/gluesys"
	"ai-storage-orchestrator/pkg/types"
)

// TestCachingMetrics_DoNotInventHitsOrSavings locks in v2.13 item 7: hit/request counters were never incremented and the
// "estimated savings" (hits*1MB, hits*10ms) were invented from them — the metrics report hit stats as not measured.
func TestCachingMetrics_DoNotInventHitsOrSavings(t *testing.T) {
	cc := NewCachingController(nil, nil)
	m := cc.GetMetrics()
	if !strings.HasPrefix(m.HitStats, "not measured") || m.TotalCachedBytes != 0 || m.VerifiedCopies != 0 {
		t.Errorf("metrics %+v", m)
	}
	b, _ := json.Marshal(m)
	for _, k := range []string{"estimated_io_saved_bytes", "estimated_time_saved_ms", "global_hit_ratio", "total_read_throughput_mbps", "total_iops"} {
		if strings.Contains(string(b), k) {
			t.Errorf("metrics still carry %s: %s", k, b)
		}
	}
	sb, _ := json.Marshal(types.CacheStats{})
	for _, k := range []string{"cache_hits", "total_requests", "hit_ratio", "read_throughput_mbps", "iops", "avg_read_latency_us"} {
		if strings.Contains(string(sb), `"`+k+`"`) {
			t.Errorf("cache stats still carry %s: %s", k, sb)
		}
	}
}

// recordingGluesys is a thread-safe gluesys.Integration fake that records which
// best-effort hints the caching controller dispatched, so tests can assert that
// eviction/tier-migration notify the storage backend (the real data-plane owner)
// rather than silently faking the work.
type recordingGluesys struct {
	mu             sync.Mutex
	prepareCalls   int
	releaseCalls   int
	placementCalls int
	usageCalls     int
	lastUsageNote  string
}

func (r *recordingGluesys) PrepareDataset(_ context.Context, _ gluesys.DatasetContext) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prepareCalls++
	return nil
}

func (r *recordingGluesys) ReleaseDatasetHint(_ context.Context, _ gluesys.DatasetContext) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.releaseCalls++
	return nil
}

func (r *recordingGluesys) ReportPodPlacement(_ context.Context, _ gluesys.DatasetContext) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.placementCalls++
	return nil
}

func (r *recordingGluesys) ReportDatasetUsage(_ context.Context, _ gluesys.DatasetContext, usage gluesys.DatasetUsage) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.usageCalls++
	r.lastUsageNote = usage.Note
	return nil
}

func (r *recordingGluesys) snapshot() (release, usage int, note string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.releaseCalls, r.usageCalls, r.lastUsageNote
}

// newTestCacheJob builds a minimal active CacheJob for controller unit tests.
// accountedBytes seeds Details.CacheSizeBytes to represent an accounted (but not
// necessarily locally-resident) cache size, used to prove eviction does not credit
// EvictedDataBytes with un-freed accounting.
func newTestCacheJob(id, pvc string, tier types.StorageTier, accountedBytes int64) *CacheJob {
	ctx, cancel := context.WithCancel(context.Background())
	return &CacheJob{
		ID:      id,
		Request: &types.CachingRequest{SourcePVC: pvc, SourceNamespace: "ns", TargetTier: tier},
		Status:  types.CachingStatusActive,
		ctx:     ctx,
		cancel:  cancel,
		Details: &types.CacheDetails{
			SourcePVC:      pvc,
			TargetTier:     tier,
			CacheSizeBytes: accountedBytes,
			Stats:          &types.CacheStats{},
		},
	}
}

// TestPerformEviction_NoCreatedClaim_NoFabrication proves that when this job holds no cache claim, eviction reports 0
// evicted bytes (never the accounted CacheSizeBytes), still transitions to inactive, and still signals the backend.
func TestPerformEviction_NoCreatedClaim_NoFabrication(t *testing.T) {
	rec := &recordingGluesys{}
	cc := NewCachingController(nil, rec)
	job := newTestCacheJob("cache-nodata", "ds2", types.TierSSD, 12345)

	cc.performEviction(job)

	if job.Details.Stats.EvictedDataBytes != 0 {
		t.Errorf("EvictedDataBytes = %d, want 0 (no claim deleted -> no fabricated eviction)", job.Details.Stats.EvictedDataBytes)
	}
	if job.Status != types.CachingStatusInactive || job.Details.Stats.LastEvictionTime == nil {
		t.Errorf("status = %s, eviction time %v", job.Status, job.Details.Stats.LastEvictionTime)
	}
	if release, _, _ := rec.snapshot(); release != 1 {
		t.Errorf("ReleaseDatasetHint calls = %d, want 1", release)
	}
}

// TestPerformTierMigration_DoesNotFabricateMove proves tier migration records the
// tier-preference change (UpdatedAt advances), notifies the storage backend of the
// new tier via ReportDatasetUsage (whose note names both tiers and states the data
// movement is the backend's responsibility), and NEVER fabricates moved-byte
// counters — the orchestrator does not move cross-tier data itself.
func TestPerformTierMigration_DoesNotFabricateMove(t *testing.T) {
	rec := &recordingGluesys{}
	cc := NewCachingController(nil, rec)

	job := newTestCacheJob("cache-tier", "ds3", types.TierSSD, 5000)
	job.Details.Stats.LoadedDataBytes = 777
	job.Details.Stats.EvictedDataBytes = 0

	cc.performTierMigration(job, types.TierSSD, types.TierNVMe)

	if job.Details.CacheSizeBytes != 5000 {
		t.Errorf("CacheSizeBytes changed to %d (must not fabricate moved bytes)", job.Details.CacheSizeBytes)
	}
	if job.Details.Stats.LoadedDataBytes != 777 || job.Details.Stats.EvictedDataBytes != 0 {
		t.Errorf("byte stats mutated: loaded=%d evicted=%d (no bytes were moved by us)", job.Details.Stats.LoadedDataBytes, job.Details.Stats.EvictedDataBytes)
	}
	if job.Details.UpdatedAt == nil {
		t.Error("UpdatedAt not advanced")
	}
	_, usage, note := rec.snapshot()
	if usage != 1 {
		t.Errorf("ReportDatasetUsage calls = %d, want 1 (backend notified of tier change)", usage)
	}
	if !strings.Contains(note, "ssd") || !strings.Contains(note, "nvme") {
		t.Errorf("tier-change note missing tier names: %q", note)
	}
}
