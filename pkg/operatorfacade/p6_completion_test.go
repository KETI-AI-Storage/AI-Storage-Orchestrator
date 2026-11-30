// Package operatorfacade는 P6 Migration 복구, polling, Snapshot 및 outbox 영속 동작을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-08
package operatorfacade

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/types"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

type sequenceFeedbackSender struct {
	errors []error
	calls  int
}

type recordingActionResultMirror struct {
	calls      int
	operatorID string
	result     *types.ActionResultV1
}

func (m *recordingActionResultMirror) RecordActionResult(_ context.Context, operatorID string, result *types.ActionResultV1) error {
	m.calls++
	m.operatorID = operatorID
	m.result = cloneResult(result)
	return nil
}

func (s *sequenceFeedbackSender) Send(context.Context, string, string) error {
	s.calls++
	if len(s.errors) == 0 {
		return nil
	}
	err := s.errors[0]
	s.errors = s.errors[1:]
	return err
}

func TestMigrationPollingWaitsForTerminalResult(t *testing.T) {
	runner := &closedLoopRunner{observations: []MigrationObservation{{Evidence: "pending"}, {Evidence: "running"}, {Terminal: true, Succeeded: true, Evidence: "ready"}}}
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, runner)
	result, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != types.ActionResultSucceeded || runner.observeCalls != 3 {
		t.Fatalf("polling did not reach terminal success: result=%#v calls=%d", result, runner.observeCalls)
	}
}

func TestMigrationPollingTerminalFailure(t *testing.T) {
	runner := &closedLoopRunner{observation: MigrationObservation{Terminal: true, Evidence: "target pod failed"}}
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, runner)
	result, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != types.ActionResultFailed || !result.RollbackRequired || runner.observeCalls != 1 {
		t.Fatalf("unexpected terminal failure: %#v calls=%d", result, runner.observeCalls)
	}
}

func TestConfigMapSnapshotRepositoryRestoresSnapshot(t *testing.T) {
	client := k8sfake.NewSimpleClientset()
	repository := NewConfigMapSnapshotRepository(client, "state")
	snapshot := measuredSnapshot("snapshot-before", "node-source", 100)
	if err := repository.Put(context.Background(), snapshot); err != nil {
		t.Fatal(err)
	}
	recreated := NewConfigMapSnapshotRepository(client, "state")
	loaded, err := recreated.Get(context.Background(), snapshotReference(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if loaded.SnapshotID != snapshot.SnapshotID || loaded.Node != "node-source" {
		t.Fatalf("unexpected restored snapshot: %#v", loaded)
	}
}

func TestMigrationDuplicateAfterStoreRecreationDoesNotExecute(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	contextStore, err := controller.NewFileContextStore("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := contextStore.Put(ctx, &types.ContextEnvelopeV1{ContextID: "context-1", TraceID: "trace-1", Scope: types.ContextScope{RunID: "run-1", StageID: "stage-1"}}, 0); err != nil {
		t.Fatal(err)
	}
	firstRunner := &closedLoopRunner{observation: MigrationObservation{Terminal: true, Succeeded: true, Evidence: "ready"}}
	first := MigrationClosedLoop{
		Enabled:         func() bool { return true },
		ContextStore:    contextStore,
		Collector:       metrics.StorageCollector{Reader: throughputReader{afterValue: 150}},
		Snapshots:       NewConfigMapSnapshotRepository(client, "state"),
		Results:         NewConfigMapActionResultStore(client),
		Runner:          firstRunner,
		PollingInterval: time.Millisecond,
		Deadline:        20 * time.Millisecond,
		EffectRules:     testEffectRules(),
	}
	firstResult, err := first.Execute(ctx, testMigrationPlan())
	if err != nil || firstResult.Status != types.ActionResultSucceeded || firstRunner.executeCalls != 1 {
		t.Fatalf("initial migration failed: result=%#v calls=%d err=%v", firstResult, firstRunner.executeCalls, err)
	}
	secondRunner := &closedLoopRunner{}
	second := first
	second.Results = NewConfigMapActionResultStore(client)
	second.Snapshots = NewConfigMapSnapshotRepository(client, "state")
	second.Runner = secondRunner
	duplicate, err := second.Execute(ctx, testMigrationPlan())
	if err != nil || duplicate.ActionID != firstResult.ActionID || duplicate.Status != firstResult.Status || secondRunner.executeCalls != 0 {
		t.Fatalf("duplicate execution was not suppressed: result=%#v calls=%d err=%v", duplicate, secondRunner.executeCalls, err)
	}
}

func TestMigrationRecoveryRestoresEffectCooldownAndSnapshotReferences(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	actionStore := NewConfigMapActionResultStore(client)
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
	before.WindowSeconds, before.CollectedAt = 60, time.Now().UTC().Add(-time.Minute)
	if err := snapshots.Put(ctx, before); err != nil {
		t.Fatal(err)
	}
	// 이동된 파드의 이동 뒤 첫 전체 구간(v2.12 판정 입력)
	afterSnap := measuredSnapshot("snapshot-after", "node-target", 150)
	afterSnap.Pod, afterSnap.WindowSeconds, afterSnap.CollectedAt = "ml/pod-1-migrated", 60, time.Now().UTC().Add(3*time.Minute)
	if err := snapshots.Put(ctx, afterSnap); err != nil {
		t.Fatal(err)
	}
	updated := *created
	updated.StorageSnapshotRef = snapshotReference(before)
	updatedContext, err := contextStore.Put(ctx, &updated, created.Revision)
	if err != nil {
		t.Fatal(err)
	}
	plan := testMigrationPlan()
	plan.ContextRevision = updatedContext.Revision
	plan.BeforeSnapshotRef = snapshotReference(before)
	if err := actionStore.PutPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	running := &types.ActionResultV1{
		APIVersion:        types.ActionAPIVersionV1,
		ActionID:          plan.ActionID,
		ActionType:        plan.ActionType,
		Target:            plan.Target,
		TraceID:           plan.TraceID,
		ContextID:         plan.ContextID,
		ContextRevision:   plan.ContextRevision,
		IdempotencyKey:    plan.IdempotencyKey,
		Status:            types.ActionResultRunning,
		OperatorID:        "migration-recovered",
		BeforeSnapshotRef: plan.BeforeSnapshotRef,
		StartedAt:         time.Now().UTC(),
	}
	plan.Parameters[paramTriggerResource] = "STORAGE_IO"
	if err := actionStore.PutPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if err := actionStore.Put(ctx, running); err != nil {
		t.Fatal(err)
	}
	runner := &closedLoopRunner{observations: []MigrationObservation{{Evidence: "still running"}, {Terminal: true, Succeeded: true, Evidence: "ready"}}}
	recovered := MigrationClosedLoop{
		Enabled:         func() bool { return true },
		ContextStore:    contextStore,
		Collector:       metrics.StorageCollector{Reader: throughputReader{afterValue: 150}},
		Snapshots:       NewConfigMapSnapshotRepository(client, "state"),
		Results:         NewConfigMapActionResultStore(client),
		Runner:          runner,
		Cooldown:        10 * time.Minute,
		PollingInterval: time.Millisecond,
		Deadline:        20 * time.Millisecond,
		EffectRules:     testEffectRules(),
	}
	if err := recovered.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	recreatedStore := NewConfigMapActionResultStore(client)
	result, err := recreatedStore.GetResultByActionID(ctx, plan.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != types.ActionResultSucceeded || result.Effect.Classification != "IMPROVED" || result.AfterSnapshotRef == "" || result.CooldownUntil.IsZero() || len(result.Outbox) != 2 {
		t.Fatalf("recovered result lost persistent state: %#v", result)
	}
	restoredPlan, err := recreatedStore.GetPlanByActionID(ctx, plan.ActionID)
	if err != nil || restoredPlan.AfterSnapshotRef != result.AfterSnapshotRef {
		t.Fatalf("action plan did not retain after snapshot: %#v err=%v", restoredPlan, err)
	}
	if _, err := NewConfigMapSnapshotRepository(client, "state").Get(ctx, result.AfterSnapshotRef); err != nil {
		t.Fatalf("after snapshot was not restored: %v", err)
	}
	cooldown, err := recreatedStore.GetMigrationCooldown(ctx, plan.Target.Namespace, plan.Target.Name, "", time.Now().UTC())
	if err != nil || cooldown == nil || cooldown.ActionID != plan.ActionID {
		t.Fatalf("cooldown was not restored: %#v err=%v", cooldown, err)
	}
}

func TestMigrationRecoveryKeepsOriginalDeadline(t *testing.T) {
	ctx := context.Background()
	store := NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())
	plan := testMigrationPlan()
	if err := store.PutPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, &types.ActionResultV1{APIVersion: types.ActionAPIVersionV1, ActionID: plan.ActionID, ActionType: plan.ActionType, Target: plan.Target, TraceID: plan.TraceID, ContextID: plan.ContextID, ContextRevision: plan.ContextRevision, IdempotencyKey: plan.IdempotencyKey, Status: types.ActionResultRunning, OperatorID: "migration-expired", StartedAt: time.Now().UTC().Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	runner := &closedLoopRunner{}
	service := MigrationClosedLoop{Results: store, Runner: runner, Deadline: 10 * time.Millisecond}
	if err := service.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	result, err := store.GetResultByActionID(ctx, plan.ActionID)
	if err != nil || result.Status != types.ActionResultTimedOut || runner.observeCalls != 0 {
		t.Fatalf("original deadline was extended: result=%#v calls=%d err=%v", result, runner.observeCalls, err)
	}
}

// TestControllerResultReconciliationIsIdempotent는 Controller 종료 갱신의 중복 Snapshot과 outbox 생성을 방지한다.
func TestControllerResultReconciliationIsIdempotent(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	actionStore := NewConfigMapActionResultStore(client)
	snapshots := NewConfigMapSnapshotRepository(client, "state")
	contextStore, err := controller.NewFileContextStore("")
	if err != nil {
		t.Fatal(err)
	}
	created, err := contextStore.Put(ctx, &types.ContextEnvelopeV1{ContextID: "context-1", TraceID: "trace-1", Scope: types.ContextScope{RunID: "run-1", StageID: "stage-1"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	before := measuredSnapshot("snapshot-controller-before", "node-source", 100)
	if err := snapshots.Put(ctx, before); err != nil {
		t.Fatal(err)
	}
	updated := *created
	updated.StorageSnapshotRef = snapshotReference(before)
	updatedContext, err := contextStore.Put(ctx, &updated, created.Revision)
	if err != nil {
		t.Fatal(err)
	}
	plan := testMigrationPlan()
	plan.ContextRevision = updatedContext.Revision
	plan.BeforeSnapshotRef = snapshotReference(before)
	if err := actionStore.PutPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	if err := actionStore.Put(ctx, &types.ActionResultV1{APIVersion: types.ActionAPIVersionV1, ActionID: plan.ActionID, ActionType: plan.ActionType, Target: plan.Target, TraceID: plan.TraceID, ContextID: plan.ContextID, ContextRevision: plan.ContextRevision, IdempotencyKey: plan.IdempotencyKey, Status: types.ActionResultRunning, OperatorID: "migration-controller", BeforeSnapshotRef: plan.BeforeSnapshotRef, StartedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	loop := MigrationClosedLoop{ContextStore: contextStore, Collector: metrics.StorageCollector{Reader: throughputReader{afterValue: 150}}, Snapshots: snapshots, Results: actionStore, EffectRules: testEffectRules(), Coordinator: &MigrationResultCoordinator{}}
	for attempt := 0; attempt < 2; attempt++ {
		if err := loop.ReconcileMigrationResult(ctx, plan.ActionID, "migration-controller", types.MigrationStatusCompleted, "ready", "pod-1-migrated"); err != nil {
			t.Fatal(err)
		}
	}
	result, err := actionStore.GetResultByActionID(ctx, plan.ActionID)
	if err != nil || result.Status != types.ActionResultSucceeded || result.AfterSnapshotRef == "" || len(result.Outbox) != 2 {
		t.Fatalf("controller reconciliation was not idempotent: %#v err=%v", result, err)
	}
	items, err := client.CoreV1().ConfigMaps("state").List(ctx, metav1.ListOptions{})
	if err != nil || len(items.Items) != 2 {
		t.Fatalf("controller reconciliation duplicated snapshots: count=%d err=%v", len(items.Items), err)
	}
}

func TestOutboxWorkerRetriesThenDelivers(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	store := NewConfigMapActionResultStore(client)
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	result := outboxTestResult(now, 3)
	if err := store.Put(ctx, result); err != nil {
		t.Fatal(err)
	}
	sender := &sequenceFeedbackSender{errors: []error{errors.New("temporary failure"), nil}}
	worker := OutboxWorker{Store: store, Sender: sender, Now: func() time.Time { return now }}
	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	loaded, err := NewConfigMapActionResultStore(client).GetResultByActionID(ctx, result.ActionID)
	if err != nil || loaded.Outbox[0].Status != "delivered" || loaded.Outbox[0].Attempts != 2 || sender.calls != 2 {
		t.Fatalf("outbox retry was not persisted: %#v calls=%d err=%v", loaded, sender.calls, err)
	}
}

// TestOutboxWorkerMirrorsDeliveryState는 전달 결과가 Migration 실행 레코드로 반영되는지 검증한다.
func TestOutboxWorkerMirrorsDeliveryState(t *testing.T) {
	ctx := context.Background()
	store := NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	result := outboxTestResult(now, 2)
	result.OperatorID = "migration-outbox"
	if err := store.Put(ctx, result); err != nil {
		t.Fatal(err)
	}
	mirror := &recordingActionResultMirror{}
	worker := OutboxWorker{Store: store, Sender: &sequenceFeedbackSender{}, Now: func() time.Time { return now }, Mirror: mirror}
	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if mirror.calls != 1 || mirror.operatorID != result.OperatorID || mirror.result == nil || mirror.result.Outbox[0].Status != "delivered" {
		t.Fatalf("outbox delivery state was not mirrored: %#v", mirror)
	}
}

// TestOutboxWorkerPersistsDeliveryInMigrationRecord는 outbox 상태가 Controller ConfigMap에도 남는지 검증한다.
func TestOutboxWorkerPersistsDeliveryInMigrationRecord(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	jobStore := controller.NewConfigMapMigrationJobStore(client)
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	record := &controller.MigrationJobRecord{ID: "migration-outbox-persisted", Request: &types.MigrationRequest{PodName: "pod-1", PodNamespace: "ml", TargetNode: "node-target"}, Status: types.MigrationStatusCompleted, ActionID: "action-outbox", TraceID: "trace-1", IdempotencyKey: "outbox-key", StartTime: now, UpdatedAt: now, Details: &types.MigrationDetails{StartTime: now}}
	if err := jobStore.Put(ctx, record); err != nil {
		t.Fatal(err)
	}
	migrationController := controller.NewMigrationController(k8s.NewClientWithClientset(client, nil), nil, controller.NewStageExecutionPlanStore())
	migrationController.SetMigrationJobStore(jobStore)
	if err := migrationController.RestoreMigrationState(ctx); err != nil {
		t.Fatal(err)
	}
	actionStore := NewConfigMapActionResultStore(client)
	result := outboxTestResult(now, 2)
	result.OperatorID = record.ID
	if err := actionStore.Put(ctx, result); err != nil {
		t.Fatal(err)
	}
	runner := ControllerMigrationRunner{Controller: migrationController}
	worker := OutboxWorker{Store: actionStore, Sender: &sequenceFeedbackSender{}, Now: func() time.Time { return now }, Mirror: runner}
	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	loaded, err := controller.NewConfigMapMigrationJobStore(client).Get(ctx, record.ID)
	if err != nil || len(loaded.Outbox) != 1 || loaded.Outbox[0].Status != "delivered" || loaded.ActionStatus != types.ActionResultSucceeded {
		t.Fatalf("Migration record did not retain outbox delivery: %#v err=%v", loaded, err)
	}
}

func TestOutboxWorkerPersistsDeadLetter(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	store := NewConfigMapActionResultStore(client)
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	result := outboxTestResult(now, 2)
	if err := store.Put(ctx, result); err != nil {
		t.Fatal(err)
	}
	sender := &sequenceFeedbackSender{errors: []error{errors.New("failure one"), errors.New("failure two")}}
	worker := OutboxWorker{Store: store, Sender: sender, Now: func() time.Time { return now }}
	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	if err := worker.ProcessOnce(ctx); err != nil {
		t.Fatal(err)
	}
	loaded, err := NewConfigMapActionResultStore(client).GetResultByActionID(ctx, result.ActionID)
	if err != nil || loaded.Outbox[0].Status != "dead-letter" || loaded.Outbox[0].Attempts != 2 || loaded.Outbox[0].LastError == "" {
		t.Fatalf("dead-letter was not persisted: %#v err=%v", loaded, err)
	}
}

func TestEffectRulesYAMLAndClassifications(t *testing.T) {
	path := filepath.Join(t.TempDir(), "effect-rules.yaml")
	contents := []byte("version: custom-v1\nimproved_throughput_ratio_min: 0.25\ndegraded_throughput_ratio_max: -0.20\n")
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	rules, err := LoadEffectRules(path)
	if err != nil {
		t.Fatal(err)
	}
	before := measuredSnapshot("before", "source", 100)
	for name, test := range map[string]struct {
		after *types.StorageSnapshotV1
		want  string
	}{
		"improved":  {after: measuredSnapshot("after-improved", "target", 130), want: "IMPROVED"},
		"no effect": {after: measuredSnapshot("after-neutral", "target", 110), want: "NO_EFFECT"},
		"degraded":  {after: measuredSnapshot("after-degraded", "target", 70), want: "DEGRADED"},
		"unknown":   {after: measuredSnapshotWithoutThroughput("after-unknown"), want: "UNKNOWN"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := classifyEffect(before, test.after, rules).Classification; got != test.want {
				t.Fatalf("classification=%s want=%s", got, test.want)
			}
		})
	}
}

func measuredSnapshot(id, node string, throughput float64) *types.StorageSnapshotV1 {
	iops := 10.0
	return &types.StorageSnapshotV1{
		APIVersion: types.StorageSnapshotAPIVersionV1,
		SnapshotID: id,
		Revision:   1,
		Pod:        "ml/pod-1",
		Node:       node,
		PVC:        "data-pvc",
		TraceID:    "trace-1",
		ContextID:  "context-1",
		Metrics: types.StorageSnapshotMetrics{
			ReadIOPS:           availableMetric(iops),
			WriteIOPS:          availableMetric(iops),
			ReadThroughputBPS:  availableMetric(throughput),
			WriteThroughputBPS: availableMetric(throughput),
		},
	}
}

func measuredSnapshotWithoutThroughput(id string) *types.StorageSnapshotV1 {
	snapshot := measuredSnapshot(id, "target", 100)
	snapshot.Metrics.ReadThroughputBPS = types.MetricSample{Availability: "unavailable", Source: "test"}
	return snapshot
}

func availableMetric(value float64) types.MetricSample {
	return types.MetricSample{Value: &value, Availability: "available", Source: "test"}
}

func testEffectRules() EffectRules {
	return EffectRules{Version: "test-v1", ImprovedThroughputRatioMin: 0.10, DegradedThroughputRatioMax: -0.10}
}

func outboxTestResult(now time.Time, maxAttempts int) *types.ActionResultV1 {
	return &types.ActionResultV1{
		APIVersion:      types.ActionAPIVersionV1,
		ActionID:        "action-outbox",
		ActionType:      types.ActionTypeMigration,
		Target:          types.ActionTarget{Kind: "Pod", Namespace: "ml", Name: "pod-1"},
		TraceID:         "trace-1",
		ContextID:       "context-1",
		ContextRevision: 1,
		IdempotencyKey:  "outbox-key",
		Status:          types.ActionResultSucceeded,
		Outbox: []types.ActionOutboxEntry{{
			EventID:       "event-1",
			Destination:   "insight-feedback",
			Payload:       `{}`,
			CreatedAt:     now,
			Status:        "pending",
			MaxAttempts:   maxAttempts,
			NextAttemptAt: now,
		}},
	}
}
