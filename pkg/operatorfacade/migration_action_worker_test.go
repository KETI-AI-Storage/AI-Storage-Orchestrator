// Package operatorfacade는 영속 Migration Action worker의 접수와 복구를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-17
package operatorfacade

import (
	"context"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func TestConfigMapActionStoreAcceptsPendingAtomicallyAndReturnsDuplicate(t *testing.T) {
	ctx := context.Background()
	store := NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())
	plan := testMigrationPlan()
	pending := pendingResultFor(plan, time.Unix(100, 0))

	first, created, err := store.Accept(ctx, plan, pending)
	if err != nil || !created || first.Status != types.ActionResultPending {
		t.Fatalf("first=%#v created=%t err=%v", first, created, err)
	}
	second, created, err := store.Accept(ctx, plan, pendingResultFor(plan, time.Unix(200, 0)))
	if err != nil || created || second.StartedAt != first.StartedAt {
		t.Fatalf("second=%#v created=%t err=%v", second, created, err)
	}
	storedPlan, err := store.GetPlanByActionID(ctx, plan.ActionID)
	if err != nil || storedPlan.IdempotencyKey != plan.IdempotencyKey {
		t.Fatalf("stored plan=%#v err=%v", storedPlan, err)
	}
}

func TestMigrationActionWorkerResumesPendingAfterStoreRecreation(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	store := NewConfigMapActionResultStore(client)
	plan := testMigrationPlan()
	if _, _, err := store.Accept(ctx, plan, pendingResultFor(plan, time.Now())); err != nil {
		t.Fatal(err)
	}
	runner := &closedLoopRunner{observation: MigrationObservation{Succeeded: true, Evidence: "ready"}}
	loop, _ := testClosedLoop(t, true, closedLoopMetricReader{}, runner)
	loop.Results = NewConfigMapActionResultStore(client)
	worker := MigrationActionWorker{Loop: loop}

	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := NewConfigMapActionResultStore(client).GetResultByActionID(ctx, plan.ActionID)
	if err != nil || result.Status != types.ActionResultSucceeded || runner.executeCalls != 1 {
		t.Fatalf("result=%#v calls=%d err=%v", result, runner.executeCalls, err)
	}
	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if runner.executeCalls != 1 {
		t.Fatalf("terminal action was executed again: %d", runner.executeCalls)
	}
}

func TestMigrationActionWorkerResumesRunningPollingWithoutReexecution(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	store := NewConfigMapActionResultStore(client)
	plan := testMigrationPlan()
	if err := store.PutPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, &types.ActionResultV1{
		ActionID: plan.ActionID, APIVersion: types.ActionAPIVersionV1, ActionType: plan.ActionType,
		Target: plan.Target, TraceID: plan.TraceID, ContextID: plan.ContextID, ContextRevision: plan.ContextRevision,
		IdempotencyKey: plan.IdempotencyKey, Status: types.ActionResultRunning, OperatorID: "migration-existing",
		Result: map[string]interface{}{}, StartedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	runner := &closedLoopRunner{observation: MigrationObservation{Succeeded: true, Evidence: "ready"}}
	loop, _ := testClosedLoop(t, true, closedLoopMetricReader{}, runner)
	before, err := loop.capture(ctx, plan, "node-source")
	if err != nil {
		t.Fatal(err)
	}
	beforeRef := snapshotReference(before)
	plan.BeforeSnapshotRef = beforeRef
	if err := store.PutPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	loop.Results = NewConfigMapActionResultStore(client)
	stored, err := store.GetResultByActionID(ctx, plan.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	stored.BeforeSnapshotRef = beforeRef
	if err := store.Put(ctx, stored); err != nil {
		t.Fatal(err)
	}
	stored, err = store.GetResultByActionID(ctx, plan.ActionID)
	if err != nil || stored.BeforeSnapshotRef != beforeRef {
		t.Fatalf("running snapshot ref=%q want=%q err=%v", stored.BeforeSnapshotRef, beforeRef, err)
	}

	if err := (MigrationActionWorker{Loop: loop}).ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := store.GetResultByActionID(ctx, plan.ActionID)
	if err != nil || result.Status != types.ActionResultSucceeded || runner.executeCalls != 0 || runner.observeCalls != 1 {
		t.Fatalf("result=%#v execute=%d observe=%d err=%v", result, runner.executeCalls, runner.observeCalls, err)
	}
}
