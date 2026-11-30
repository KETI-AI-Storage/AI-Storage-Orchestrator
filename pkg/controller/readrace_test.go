package controller

// Race-detector tests for read-side data races in controller accessors.
//
// DESIGN:
//   - Each test spawns a background goroutine that mutates state under the
//     controller's own Lock (using the real code path that holds the lock).
//   - The main goroutine concurrently calls the read accessor in a tight loop
//     and dereferences the returned pointer / range-iterates returned slices.
//   - Before the fix, `go test -race ./pkg/controller/` flags a DATA RACE.
//   - After the fix, the test must pass under -race with no races reported.
//
// We keep the test helpers minimal so they compile regardless of which
// controller is easy to instantiate without a real K8s cluster.

import (
	"sync"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// ---------------------------------------------------------------------------
// Test 1 – ProvisioningController.GetMetrics() data race
//
// pc.GetMetrics() returned the LIVE *pc.metrics pointer before the fix;
// the background goroutine increments pc.metrics.ActiveProvisionings under Lock
// while the reader dereferences the returned pointer (field read = write race).
// ---------------------------------------------------------------------------

func TestProvisioningGetMetrics_NoDataRace(t *testing.T) {
	pc := NewProvisioningController(new(MockK8sClient), nil, nil, nil)

	// Pre-seed a provisioning so the writer has something to touch.
	pc.provisioningsMux.Lock()
	pc.metrics.TotalProvisionings = 1
	pc.metrics.ActiveProvisionings = 1
	pc.provisioningsMux.Unlock()

	const iterations = 2000
	done := make(chan struct{})

	// Writer goroutine: repeatedly increment pc.metrics under Lock —
	// the same path executeProvisioning/CreateProvisioning takes.
	go func() {
		defer close(done)
		for i := 0; i < iterations; i++ {
			pc.provisioningsMux.Lock()
			pc.metrics.ActiveProvisionings++
			pc.metrics.TotalProvisionings++
			pc.provisioningsMux.Unlock()
		}
	}()

	// Reader goroutine (main): call GetMetrics and DEREFERENCE a field.
	// Before the fix GetMetrics returns pc.metrics directly, so the field read
	// below races with the Lock-protected write above.
	for i := 0; i < iterations; i++ {
		m := pc.GetMetrics()
		_ = m.ActiveProvisionings // dereference – races if m == pc.metrics
		_ = m.TotalProvisionings
	}

	<-done
}

// ---------------------------------------------------------------------------
// Test 2 – MigrationController.GetMigrationStatus() Details pointer race
//
// GetMigrationStatus() returned job.Details directly; recordStageTransition()
// appends to job.Details.StageHistory under migrationsMux.Lock.
// Iterating the returned slice races with the concurrent append.
// ---------------------------------------------------------------------------

func TestMigrationGetStatus_DetailsSlice_NoDataRace(t *testing.T) {
	// MigrationController requires a *k8s.Client, not the interface — instantiate
	// the struct directly to avoid needing a real cluster connection.
	mc := &MigrationController{
		migrations:    make(map[string]*MigrationJob),
		metrics:       &types.MigrationMetrics{},
		concurrencyCh: make(chan struct{}, 10),
	}

	// Create a job manually.
	job := &MigrationJob{
		ID:     "race-test-job",
		Status: types.MigrationStatusRunning,
		Details: &types.MigrationDetails{
			StartTime:    time.Now(),
			StageHistory: make([]types.StageTransition, 0, 8),
		},
	}
	mc.migrations[job.ID] = job

	const iterations = 2000
	var wg sync.WaitGroup

	// Writer goroutine: repeatedly call recordStageTransition, which appends to
	// job.Details.StageHistory under migrationsMux.Lock.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			_ = mc.recordStageTransition(job, "test-stage", "started", "/", "")
		}
	}()

	// Reader goroutine (main): call GetMigrationStatus and RANGE over the
	// returned StageHistory slice.  Before the fix Details is the live pointer,
	// so ranging its slice races with the writer's append.
	for i := 0; i < iterations; i++ {
		resp, err := mc.GetMigrationStatus(job.ID)
		if err != nil || resp == nil || resp.Details == nil {
			continue
		}
		for range resp.Details.StageHistory { // range races if backing array shared
		}
	}

	wg.Wait()
}
