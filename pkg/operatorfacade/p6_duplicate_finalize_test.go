// Package operatorfacade: reproduction of the duplicate P6 finalization seen in the e2e run
// (trace tr-2dd3d20ac588ebd4, action migration-b1874689c9018c2e275a213c, v2.13.0-rc12 beb7ed7).
//
// Interleaving reproduced:
//  1. The worker poller (pollAndFinalize) observes Succeeded and blocks on Coordinator.mu while
//     the controller sink (ReconcileMigrationResult) holds it and runs finalizeSuccess (the
//     report-rule effect window is ~6 min, far longer than MIGRATION_POLL_DEADLINE=5m).
//  2. The poller's pollCtx deadline expires while it waits for the lock.
//  3. The sink persists the terminal result and bumps the context revision, then releases the lock.
//  4. The poller acquires the lock; persistedTerminalResult(pollCtx) fails with
//     "context deadline exceeded" (real client-go checks ctx before the LIST) and the read error
//     is treated as "not terminal", so a second finalizeSuccess runs and rewrites the plan with
//     its stale context revision / after-snapshot.
package operatorfacade

import (
	"context"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

// ctxAwareActionStore emulates real client-go: an API call made with an expired/cancelled
// context fails before reaching the apiserver. (The fake clientset ignores ctx.)
type ctxAwareActionStore struct {
	*ConfigMapActionResultStore
}

func (s ctxAwareActionStore) GetResultByActionID(ctx context.Context, actionID string) (*types.ActionResultV1, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.ConfigMapActionResultStore.GetResultByActionID(ctx, actionID)
}

func TestLatePollerDoesNotRefinalizeAfterControllerSinkFinalized(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	actionStore := ctxAwareActionStore{NewConfigMapActionResultStore(client)}
	snapshots := NewConfigMapSnapshotRepository(client, "state")
	contextStore, err := controller.NewFileContextStore("")
	if err != nil {
		t.Fatal(err)
	}
	created, err := contextStore.Put(ctx, &types.ContextEnvelopeV1{ContextID: "context-1", TraceID: "trace-1", Scope: types.ContextScope{RunID: "run-1", StageID: "stage-1"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	before := measuredSnapshot("snapshot-before", "node-source", 100)
	if err := snapshots.Put(ctx, before); err != nil {
		t.Fatal(err)
	}
	updated := *created
	updated.StorageSnapshotRef = snapshotReference(before)
	beforeCtx, err := contextStore.Put(ctx, &updated, created.Revision)
	if err != nil {
		t.Fatal(err)
	}

	// The poller's in-memory plan (what execute() holds after match/diagnosis).
	pollerPlan := testMigrationPlan()
	pollerPlan.ContextRevision = beforeCtx.Revision
	pollerPlan.BeforeSnapshotRef = snapshotReference(before)
	if err := actionStore.PutPlan(ctx, pollerPlan); err != nil {
		t.Fatal(err)
	}
	startedAt := time.Now().UTC()
	running := &types.ActionResultV1{APIVersion: types.ActionAPIVersionV1, ActionID: pollerPlan.ActionID, ActionType: pollerPlan.ActionType, Target: pollerPlan.Target, TraceID: pollerPlan.TraceID, ContextID: pollerPlan.ContextID, ContextRevision: pollerPlan.ContextRevision, IdempotencyKey: pollerPlan.IdempotencyKey, Status: types.ActionResultRunning, OperatorID: "migration-1", BeforeSnapshotRef: pollerPlan.BeforeSnapshotRef, StartedAt: startedAt}
	if err := actionStore.Put(ctx, running); err != nil {
		t.Fatal(err)
	}

	runner := &closedLoopRunner{observation: MigrationObservation{Terminal: true, Succeeded: true, Evidence: "Migration completed successfully"}}
	loop := MigrationClosedLoop{
		ContextStore: contextStore, Collector: metrics.StorageCollector{Reader: throughputReader{afterValue: 150}},
		Snapshots: snapshots, Results: actionStore, Runner: runner, EffectRules: testEffectRules(),
		Coordinator:     &MigrationResultCoordinator{},
		PollingInterval: 5 * time.Millisecond,
		Deadline:        80 * time.Millisecond, // stands in for MIGRATION_POLL_DEADLINE=5m
	}

	// (1) The controller sink owns the coordinator lock (it is inside its ~6 min effect window).
	loop.Coordinator.mu.Lock()

	// (2) Worker poller: observes Succeeded and blocks in finalizeObserved on the shared lock.
	type pollOutcome struct {
		result *types.ActionResultV1
		err    error
	}
	done := make(chan pollOutcome, 1)
	go func() {
		r, e := loop.pollAndFinalize(ctx, cloneTestPlan(pollerPlan), cloneResult(running))
		done <- pollOutcome{r, e}
	}()
	// Let pollCtx (80ms) expire while the poller is waiting for the lock.
	time.Sleep(250 * time.Millisecond)

	// (3) What ReconcileMigrationResult does under the lock: load plan/result, finalizeSuccess.
	sinkPlan, err := actionStore.GetPlanByActionID(ctx, pollerPlan.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	sinkRunning, err := actionStore.GetResultByActionID(ctx, pollerPlan.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	first, err := loop.finalizeSuccess(context.WithoutCancel(ctx), sinkPlan, sinkRunning, MigrationObservation{Terminal: true, Succeeded: true, Evidence: "Migration completed successfully", NewPodName: "pod-1-migrated"})
	if err != nil || first.Status != types.ActionResultSucceeded {
		t.Fatalf("controller-sink finalization failed: %#v err=%v", first, err)
	}
	planAfterFirst, err := actionStore.GetPlanByActionID(ctx, pollerPlan.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	ctxAfterFirst, err := contextStore.Get(ctx, "context-1")
	if err != nil {
		t.Fatal(err)
	}
	snapsAfterFirst, err := client.CoreV1().ConfigMaps("state").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	loop.Coordinator.mu.Unlock()

	// (4) The poller now acquires the lock with an expired pollCtx.
	var out pollOutcome
	select {
	case out = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("poller did not return")
	}
	if out.err != nil {
		t.Fatalf("late poller returned error: %v", out.err)
	}
	if out.result == nil || out.result.Status != types.ActionResultSucceeded || out.result.AfterSnapshotRef != first.AfterSnapshotRef {
		t.Fatalf("late poller must return the already-persisted terminal result: got %#v want after=%s", out.result, first.AfterSnapshotRef)
	}

	planAfterSecond, err := actionStore.GetPlanByActionID(ctx, pollerPlan.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	if planAfterSecond.ContextRevision != planAfterFirst.ContextRevision || planAfterSecond.AfterSnapshotRef != planAfterFirst.AfterSnapshotRef {
		t.Errorf("second finalization rewrote the persisted plan: context_revision %d -> %d, after_snapshot_ref %q -> %q (incident: rev 5 -> 4, ...-6@1 -> ...-12@1)",
			planAfterFirst.ContextRevision, planAfterSecond.ContextRevision, planAfterFirst.AfterSnapshotRef, planAfterSecond.AfterSnapshotRef)
	}
	ctxAfterSecond, err := contextStore.Get(ctx, "context-1")
	if err != nil {
		t.Fatal(err)
	}
	if ctxAfterSecond.Revision != ctxAfterFirst.Revision {
		t.Errorf("second finalization changed the context: revision %d -> %d", ctxAfterFirst.Revision, ctxAfterSecond.Revision)
	}
	snapsAfterSecond, err := client.CoreV1().ConfigMaps("state").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(snapsAfterSecond.Items) != len(snapsAfterFirst.Items) {
		t.Errorf("second finalization captured extra after snapshots: %d -> %d", len(snapsAfterFirst.Items), len(snapsAfterSecond.Items))
	}
	stored, err := actionStore.GetResultByActionID(ctx, pollerPlan.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Outbox) != 2 || stored.CompletedAt != first.CompletedAt {
		t.Errorf("terminal result changed: outbox=%d completed_at %s -> %s", len(stored.Outbox), first.CompletedAt, stored.CompletedAt)
	}
}

func cloneTestPlan(plan *types.ActionPlanV1) *types.ActionPlanV1 {
	copied := *plan
	copied.Parameters = map[string]interface{}{}
	for k, v := range plan.Parameters {
		copied.Parameters[k] = v
	}
	return &copied
}
