// Package operatorfacade는 Migration Closed Loop의 상태와 안전 장치를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package operatorfacade

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

type closedLoopMetricReader struct{ unavailable, stale bool }

func (r closedLoopMetricReader) ReadStorageMetrics(context.Context, metrics.StorageIdentity) (metrics.StorageMetricObservation, error) {
	if r.unavailable {
		return metrics.StorageMetricObservation{Source: "test"}, nil
	}
	value := 10.0
	return metrics.StorageMetricObservation{ReadIOPS: &value, WriteIOPS: &value, Source: "test", Stale: r.stale}, nil
}

type throughputReader struct {
	afterUnavailable bool
	afterStale       bool
	afterValue       float64
}

func (r throughputReader) ReadStorageMetrics(_ context.Context, identity metrics.StorageIdentity) (metrics.StorageMetricObservation, error) {
	value := 10.0
	throughput := 100.0
	if identity.Node == "node-target" {
		throughput = r.afterValue
		if r.afterUnavailable {
			return metrics.StorageMetricObservation{Source: "test"}, nil
		}
		if r.afterStale {
			return metrics.StorageMetricObservation{ReadIOPS: &value, WriteIOPS: &value, ReadThroughputBPS: &throughput, WriteThroughputBPS: &throughput, Source: "test", Stale: true}, nil
		}
	}
	return metrics.StorageMetricObservation{ReadIOPS: &value, WriteIOPS: &value, ReadThroughputBPS: &throughput, WriteThroughputBPS: &throughput, Source: "test"}, nil
}

type closedLoopRunner struct {
	executeCalls int
	executeErr   error
	observation  MigrationObservation
	observations []MigrationObservation
	observeCalls int
	observeErr   error
	mu           sync.Mutex
}

func (r *closedLoopRunner) Execute(context.Context, *types.ActionPlanV1) (string, error) {
	r.executeCalls++
	return "migration-1", r.executeErr
}

func (r *closedLoopRunner) Observe(context.Context, string) (MigrationObservation, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observeCalls++
	if len(r.observations) > 0 {
		observation := r.observations[0]
		r.observations = r.observations[1:]
		return withMigratedPod(observation), r.observeErr
	}
	return withMigratedPod(r.observation), r.observeErr
}

func TestMigrationClosedLoopDisabledPerformsDryRunWithBeforeSnapshot(t *testing.T) {
	runner := &closedLoopRunner{}
	service, store := testClosedLoop(t, false, closedLoopMetricReader{}, runner)
	result, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != types.ActionResultExecutionDisabled || !result.DryRun || result.BeforeSnapshotRef == "" || runner.executeCalls != 0 {
		t.Fatalf("unexpected disabled result: %#v, execute calls=%d", result, runner.executeCalls)
	}
	contextEnvelope, err := store.Get(context.Background(), "context-1")
	if err != nil || contextEnvelope.StorageSnapshotRef != result.BeforeSnapshotRef {
		t.Fatalf("before snapshot reference was not saved to context: %#v, %v", contextEnvelope, err)
	}
}

func TestMigrationClosedLoopSuccessAndDuplicate(t *testing.T) {
	runner := &closedLoopRunner{observation: MigrationObservation{Succeeded: true, Evidence: "ready"}}
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, runner)
	plan := testMigrationPlan()
	first, err := service.Execute(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil {
		t.Fatal(err)
	}
	if first.Status != types.ActionResultSucceeded || first.BeforeSnapshotRef == "" || first.AfterSnapshotRef == "" || runner.executeCalls != 1 {
		t.Fatalf("unexpected successful result: %#v, calls=%d", first, runner.executeCalls)
	}
	if second.Status != types.ActionResultSucceeded || second.OperatorID != first.OperatorID {
		t.Fatalf("duplicate must return stored action result: %#v", second)
	}
}

func TestMigrationClosedLoopFailureAndTimeoutRequireRollback(t *testing.T) {
	for name, runner := range map[string]*closedLoopRunner{
		"execute failure": {executeErr: errors.New("execute failed")},
		"timeout":         {observation: MigrationObservation{TimedOut: true}},
	} {
		t.Run(name, func(t *testing.T) {
			service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, runner)
			plan := testMigrationPlan()
			plan.IdempotencyKey = name
			result, err := service.Execute(context.Background(), plan)
			if err != nil {
				t.Fatal(err)
			}
			if !result.RollbackRequired || result.BeforeSnapshotRef == "" {
				t.Fatalf("expected rollback-aware result, got %#v", result)
			}
			if name == "timeout" && result.Status != types.ActionResultTimedOut {
				t.Fatalf("expected timeout, got %s", result.Status)
			}
		})
	}
}

func TestMigrationClosedLoopRejectsMetricMissingStaleAndContextCASConflict(t *testing.T) {
	for name, reader := range map[string]closedLoopMetricReader{
		"missing": {unavailable: true},
		"stale":   {stale: true},
	} {
		t.Run(name, func(t *testing.T) {
			service, _ := testClosedLoop(t, true, reader, &closedLoopRunner{})
			plan := testMigrationPlan()
			plan.IdempotencyKey = name
			result, err := service.Execute(context.Background(), plan)
			if err != nil || result.Status != types.ActionResultFailed || result.BeforeSnapshotRef != "" {
				t.Fatalf("expected missing/stale capture failure, result=%#v err=%v", result, err)
			}
		})
	}
	t.Run("context CAS conflict", func(t *testing.T) {
		service, store := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{})
		current, err := store.Get(context.Background(), "context-1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Put(context.Background(), current, current.Revision); err != nil {
			t.Fatal(err)
		}
		result, err := service.Execute(context.Background(), testMigrationPlan())
		if err != nil || result.Status != types.ActionResultFailed || result.Error == "" {
			t.Fatalf("expected CAS failure result, got %#v err=%v", result, err)
		}
		// 실행 전 실패도 효과 UNKNOWN + 사유 + unverified(모든 실패 경로 공통)
		if result.Effect.Classification != "UNKNOWN" || result.Effect.Reason == "" || result.Verification != types.VerificationUnverified {
			t.Fatalf("pre-migration failure must state why effect is unknown: %#v", result.Effect)
		}
	})
}

func TestFileActionResultStoreRestoresIdempotencyResult(t *testing.T) {
	path := t.TempDir() + "/actions.json"
	store, err := NewFileActionResultStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), &types.ActionResultV1{IdempotencyKey: "key", Status: types.ActionResultSucceeded}); err != nil {
		t.Fatal(err)
	}
	restored, err := NewFileActionResultStore(path)
	if err != nil {
		t.Fatal(err)
	}
	result, err := restored.GetByIdempotencyKey(context.Background(), "key")
	if err != nil || result == nil || result.Status != types.ActionResultSucceeded {
		t.Fatalf("expected restored action result, got %#v err=%v", result, err)
	}
}

func TestConfigMapActionResultStoreRestoresIdempotencyAfterRecreation(t *testing.T) {
	client := k8sfake.NewSimpleClientset()
	store := NewConfigMapActionResultStore(client)
	result := &types.ActionResultV1{ActionID: "action-1", IdempotencyKey: "key-1", Target: types.ActionTarget{Namespace: "ml"}, Status: types.ActionResultSucceeded, Outbox: []types.ActionOutboxEntry{{EventID: "event-1"}}}
	if err := store.Put(context.Background(), result); err != nil {
		t.Fatal(err)
	}
	recreated := NewConfigMapActionResultStore(client)
	loaded, err := recreated.GetByIdempotencyKey(context.Background(), "key-1")
	if err != nil || loaded == nil || loaded.ActionID != "action-1" || len(loaded.Outbox) != 1 {
		t.Fatalf("unexpected recovered result %#v err=%v", loaded, err)
	}
}

func TestConfigMapActionResultStoreDoesNotOverwriteTerminalState(t *testing.T) {
	ctx := context.Background()
	client := k8sfake.NewSimpleClientset()
	store := NewConfigMapActionResultStore(client)
	now := time.Now().UTC()
	terminal := &types.ActionResultV1{
		ActionID: "action-terminal", IdempotencyKey: "key-terminal", Target: types.ActionTarget{Namespace: "ml"},
		Status: types.ActionResultSucceeded, CompletedAt: now,
		Outbox: []types.ActionOutboxEntry{{EventID: "event-terminal", Status: "delivered", Attempts: 1, DeliveredAt: now}},
	}
	if err := store.Put(ctx, terminal); err != nil {
		t.Fatal(err)
	}
	staleRunning := cloneResult(terminal)
	staleRunning.Status = types.ActionResultRunning
	staleRunning.CompletedAt = time.Time{}
	staleRunning.Outbox[0].Status = "pending"
	staleRunning.Outbox[0].Attempts = 0
	staleRunning.Outbox[0].DeliveredAt = time.Time{}
	if err := store.Put(ctx, staleRunning); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.GetResultByActionID(ctx, terminal.ActionID)
	if err != nil || loaded.Status != types.ActionResultSucceeded || loaded.CompletedAt.IsZero() || len(loaded.Outbox) != 1 || loaded.Outbox[0].Status != "delivered" {
		t.Fatalf("terminal result or delivered outbox regressed: result=%#v err=%v", loaded, err)
	}
}

// v2.12: 처리량 판정은 같은 워크로드 파드의 전체 구간끼리 비교한다(원본 파드 → 이동된 파드).
func windowSnap(id, pod, node string, at time.Time, tput float64) *types.StorageSnapshotV1 {
	s := measuredSnapshot(id, node, tput)
	s.Pod, s.CollectedAt, s.WindowSeconds = pod, at, 60
	return s
}

func TestMigrationClosedLoopAfterSnapshotAndRollbackDecision(t *testing.T) {
	now := time.Now().UTC()
	repo := &listRepo{items: []*types.StorageSnapshotV1{windowSnap("before", "ml/pod-1", "node-source", now.Add(-time.Minute), 200)},
		late: windowSnap("after", "ml/pod-1-migrated", "node-target", now.Add(3*time.Minute), 10)}
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
	service.Snapshots = repo
	plan := testMigrationPlan()
	plan.Parameters[paramTriggerResource] = "STORAGE_IO"
	result, err := service.Execute(context.Background(), plan)
	if err != nil || result.Status != types.ActionResultRollbackNotSupported || !result.RollbackRequired || result.Effect.Classification != "DEGRADED" {
		t.Fatalf("expected degraded + rollback-not-supported (rollback disabled) %#v err=%v", result, err)
	}
	if result.FrozenUntil.IsZero() {
		t.Fatalf("degraded workload must be frozen")
	}

	// 측정 실패 ≠ 실행 실패(v2.9): 이동된 파드의 전체 구간을 얻지 못하면 succeeded + UNKNOWN + 사유.
	repo = &listRepo{items: []*types.StorageSnapshotV1{windowSnap("before", "ml/pod-1", "node-source", now.Add(-time.Minute), 200),
		// 이동된 파드의 부분 구간(30s)은 쓰지 않는다
		func() *types.StorageSnapshotV1 {
			x := windowSnap("partial", "ml/pod-1-migrated", "node-target", now.Add(3*time.Minute), 10)
			x.WindowSeconds = 30
			return x
		}()}}
	service, _ = testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
	service.Snapshots = repo
	plan = testMigrationPlan()
	plan.Parameters[paramTriggerResource] = "STORAGE_IO"
	result, err = service.Execute(context.Background(), plan)
	if err != nil || result.Status != types.ActionResultSucceeded || result.RollbackRequired {
		t.Fatalf("measurement failure must not be execution failure %#v err=%v", result, err)
	}
	if result.Effect.Classification != "UNKNOWN" || !strings.Contains(result.Effect.Reason, "migrated pod ml/pod-1-migrated") ||
		result.Verification != types.VerificationUnverified || result.VerificationReason == "" {
		t.Fatalf("unverified success must be explicit: effect=%#v verification=%q reason=%q", result.Effect, result.Verification, result.VerificationReason)
	}
	if result.CooldownUntil.IsZero() {
		t.Fatalf("executed migration still sets cooldown")
	}
}

func TestMigrationClosedLoopVerifiedEffect(t *testing.T) {
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
	result, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil || result.Status != types.ActionResultSucceeded {
		t.Fatalf("result=%#v err=%v", result, err)
	}
	if result.Effect.Classification == "UNKNOWN" {
		if result.Verification != types.VerificationUnverified {
			t.Fatalf("UNKNOWN effect must be unverified: %#v", result)
		}
	} else if result.Verification != types.VerificationVerified || result.VerificationReason != "" {
		t.Fatalf("measured effect must be verified: %q %q", result.Verification, result.VerificationReason)
	}
}

func TestMigrationClosedLoopCooldownSkipsExecution(t *testing.T) {
	runner := &closedLoopRunner{observation: MigrationObservation{Succeeded: true}}
	service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, runner)
	first, err := service.Execute(context.Background(), testMigrationPlan())
	if err != nil || first.Status != types.ActionResultSucceeded {
		t.Fatalf("first=%#v err=%v", first, err)
	}
	secondPlan := testMigrationPlan()
	secondPlan.IdempotencyKey = "migration-second"
	second, err := service.Execute(context.Background(), secondPlan)
	if err != nil || second.Status != types.ActionResultCooldown || runner.executeCalls != 1 {
		t.Fatalf("second=%#v calls=%d err=%v", second, runner.executeCalls, err)
	}
}

// TestClosedLoopPropagatesTraceAndMatch는 Execute가 Context/MatchResult/Result에 trace_id를
// 전파하고, ActionPlan -> MigrationRequest 변환 시 PolicyAnnotations에 keti.apollo/trace-id를
// 실어 보내는지 검증한다. MigrationRunner로 ControllerMigrationRunner를 실제로 사용해(가짜
// closedLoopRunner 대신) migrationControllerStub이 받는 MigrationRequest를 그대로 관찰한다.
func TestClosedLoopPropagatesTraceAndMatch(t *testing.T) {
	store, err := controller.NewFileContextStore("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(context.Background(), &types.ContextEnvelopeV1{ContextID: "context-1", TraceID: "trace-1", Scope: types.ContextScope{RunID: "run-1", StageID: "stage-1"}}, 0); err != nil {
		t.Fatal(err)
	}
	stub := &migrationControllerStub{response: &types.MigrationResponse{MigrationID: "migration-1", Status: types.MigrationStatusCompleted, Message: "done"}}
	service := MigrationClosedLoop{
		Enabled:         func() bool { return true },
		ContextStore:    store,
		Collector:       metrics.StorageCollector{Reader: closedLoopMetricReader{}},
		Snapshots:       &MemorySnapshotRepository{},
		Results:         NewMemoryActionResultStore(),
		Runner:          ControllerMigrationRunner{Controller: stub, Timeout: 5 * time.Second},
		PollingInterval: time.Millisecond,
		Deadline:        10 * time.Millisecond,
		EffectRules: EffectRules{
			Version:                    "test-v1",
			ImprovedThroughputRatioMin: 0.10,
			DegradedThroughputRatioMax: -0.10,
		},
	}
	plan := testMigrationPlan()
	result, err := service.Execute(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	if result.TraceID != "trace-1" {
		t.Fatalf("expected returned ActionResultV1.TraceID to propagate, got %#v", result)
	}
	envelope, err := store.Get(context.Background(), "context-1")
	if err != nil {
		t.Fatal(err)
	}
	if envelope.Revision <= 1 {
		t.Fatalf("expected context revision to advance past the initial revision, got %#v", envelope)
	}
	if envelope.MatchResultRef == "" {
		t.Fatalf("expected match_result_ref to be populated on the context, got %#v", envelope)
	}
	if stub.received == nil || stub.received.PolicyAnnotations["keti.apollo/trace-id"] != "trace-1" {
		t.Fatalf("expected MigrationRequest.PolicyAnnotations[keti.apollo/trace-id]=trace-1, got %#v", stub.received)
	}
}

func testClosedLoop(t *testing.T, enabled bool, reader closedLoopMetricReader, runner *closedLoopRunner) (MigrationClosedLoop, controller.ContextStore) {
	t.Helper()
	store, err := controller.NewFileContextStore("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(context.Background(), &types.ContextEnvelopeV1{ContextID: "context-1", TraceID: "trace-1", Scope: types.ContextScope{RunID: "run-1", StageID: "stage-1"}}, 0); err != nil {
		t.Fatal(err)
	}
	return MigrationClosedLoop{
		Enabled:         func() bool { return enabled },
		ContextStore:    store,
		Collector:       metrics.StorageCollector{Reader: reader},
		Snapshots:       &MemorySnapshotRepository{},
		Results:         NewMemoryActionResultStore(),
		Runner:          runner,
		PollingInterval: time.Millisecond,
		Deadline:        10 * time.Millisecond,
		EffectRules: EffectRules{
			Version:                    "test-v1",
			ImprovedThroughputRatioMin: 0.10,
			DegradedThroughputRatioMax: -0.10,
		},
	}, store
}

func testMigrationPlan() *types.ActionPlanV1 {
	return &types.ActionPlanV1{APIVersion: types.ActionAPIVersionV1, ActionID: "action-1", ActionType: types.ActionTypeMigration, Target: types.ActionTarget{Kind: "Pod", Namespace: "ml", Name: "pod-1", NodeName: "node-target"}, TraceID: "trace-1", ContextID: "context-1", ContextRevision: 1, IdempotencyKey: "migration-key", Parameters: map[string]interface{}{"source_node": "node-source", "pvc": "data-pvc"}}
}

// 실행 실패·타임아웃도 효과는 UNKNOWN이되 사유를 남긴다(측정 불가 = unavailable + 기능적 사유, v2.9).
func TestMigrationClosedLoopFailureEffectStatesReason(t *testing.T) {
	for name, obs := range map[string]MigrationObservation{
		"failed":    {Terminal: true, Evidence: "controller-managed pod migration is unsupported (ControllerManagedPodUnsupported)"},
		"timed out": {Terminal: true, TimedOut: true, Evidence: "stage decode timeout"},
	} {
		service, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: obs})
		plan := testMigrationPlan()
		plan.IdempotencyKey = name
		result, err := service.Execute(context.Background(), plan)
		if err != nil || (result.Status != types.ActionResultFailed && result.Status != types.ActionResultTimedOut) {
			t.Fatalf("%s: result=%#v err=%v", name, result, err)
		}
		if result.Effect.Classification != "UNKNOWN" || !strings.Contains(result.Effect.Reason, obs.Evidence) ||
			result.Verification != types.VerificationUnverified || result.VerificationReason == "" {
			t.Fatalf("%s: failure must state why effect is unknown: effect=%#v verification=%q/%q", name, result.Effect, result.Verification, result.VerificationReason)
		}
	}
}

// withMigratedPod는 실제 러너처럼 성공한 마이그레이션에 이동된 파드 이름을 채운다.
func withMigratedPod(o MigrationObservation) MigrationObservation {
	if o.Succeeded && o.NewPodName == "" {
		o.NewPodName = "pod-1-migrated"
	}
	return o
}
