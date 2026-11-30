package controller

import (
	"testing"

	"ai-storage-orchestrator/pkg/storagebackend"
	"ai-storage-orchestrator/pkg/types"
)

// TestCachingHintsThroughNotConnectedAdapter proves the controller's best-effort hints, routed through the
// default storage backend adapter (none), are recorded as not_connected (never sent) and the caching
// operation still completes (callers degrade instead of failing).
func TestCachingHintsThroughNotConnectedAdapter(t *testing.T) {
	for _, a := range []storagebackend.Adapter{storagebackend.NewNone(), storagebackend.NewMantaFS(""), storagebackend.NewFlexA()} {
		bridge := storagebackend.NewHintBridge(a, nil)
		cc := NewCachingController(nil, bridge)
		job := newTestCacheJob("cache-nc-"+a.Name(), "ds-nc", types.TierSSD, 10)

		cc.performEviction(job)
		cc.performTierMigration(job, types.TierSSD, types.TierNVMe)

		if job.Status != types.CachingStatusInactive && job.Status != types.CachingStatusActive {
			t.Fatalf("%s: caching operation must complete despite no backend, status=%s", a.Name(), job.Status)
		}
		recs := bridge.Recorder().Recent()
		if len(recs) != 2 {
			t.Fatalf("%s: want 2 recorded hints (release + tier change), got %+v", a.Name(), recs)
		}
		for _, r := range recs {
			if r.Status != storagebackend.StatusNotConnected || r.Adapter != a.Name() || r.Reason == "" {
				t.Fatalf("%s: hint must be recorded not_connected with reason, got %+v", a.Name(), r)
			}
		}
		if bridge.Recorder().Counts()[storagebackend.StatusSent] != 0 {
			t.Fatalf("%s: nothing may be recorded as sent", a.Name())
		}
	}
}
