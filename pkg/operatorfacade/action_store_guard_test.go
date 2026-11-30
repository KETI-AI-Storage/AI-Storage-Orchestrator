// Package operatorfacade: ActionResult/ActionPlan 저장소의 덮어쓰기 가드(중복 종결 대비) 시험.
package operatorfacade

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func rollbackPendingStore(t *testing.T) (*ConfigMapActionResultStore, *types.ActionResultV1) {
	t.Helper()
	ctx := context.Background()
	store := NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())
	running := outboxTestResult(time.Now().UTC(), 5)
	running.Status, running.Outbox = types.ActionResultRunning, nil
	if err := store.Put(ctx, running); err != nil {
		t.Fatal(err)
	}
	pending := cloneResult(running)
	pending.Status, pending.RollbackActionID = types.ActionResultRollbackPending, "migration-rb-1"
	pending.Outbox = []types.ActionOutboxEntry{{EventID: "action-outbox:insight-feedback", Destination: "insight-feedback", Status: "delivered", Attempts: 1, MaxAttempts: 5}}
	if err := store.Put(ctx, pending); err != nil {
		t.Fatal(err)
	}
	return store, pending
}

// 롤백 대기(rollback_pending)는 늦게 도착한 일반 결과(failed/succeeded/중복 rollback_pending, 다른 롤백의 rollback_failed)로 덮이지 않는다.
func TestStoreKeepsRollbackPendingAgainstLateResults(t *testing.T) {
	ctx := context.Background()
	for _, late := range []struct {
		status     types.ActionResultStatus
		rollbackID string
	}{
		{types.ActionResultFailed, ""},
		{types.ActionResultSucceeded, ""},
		{types.ActionResultTimedOut, ""},
		{types.ActionResultRollbackPending, "migration-rb-1"},
		{types.ActionResultRollbackFailed, ""},               // decideRollback 재실행이 만든 rollback_failed(롤백 접수 전)
		{types.ActionResultRolledBack, "migration-rb-other"}, // 다른 롤백 action 의 결과
	} {
		store, pending := rollbackPendingStore(t)
		incoming := cloneResult(pending)
		incoming.Status, incoming.RollbackActionID = late.status, late.rollbackID
		incoming.Outbox = []types.ActionOutboxEntry{{EventID: "action-outbox:insight-feedback", Destination: "insight-feedback", Status: "pending", MaxAttempts: 5}}
		if err := store.Put(ctx, incoming); err != nil {
			t.Fatal(err)
		}
		stored, err := store.GetResultByActionID(ctx, pending.ActionID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.Status != types.ActionResultRollbackPending || stored.RollbackActionID != "migration-rb-1" {
			t.Errorf("late %s(rb=%q) overwrote rollback_pending: status=%s rb=%q", late.status, late.rollbackID, stored.Status, stored.RollbackActionID)
		}
		if len(stored.Outbox) != 1 || stored.Outbox[0].Status != "delivered" {
			t.Errorf("late %s reset the outbox: %+v", late.status, stored.Outbox)
		}
	}
}

// 롤백 흐름 자체의 전이(rollback_pending → rolled_back / rollback_failed, 같은 rollback action)는 그대로 저장된다.
func TestStoreAppliesRollbackOutcomeOverRollbackPending(t *testing.T) {
	ctx := context.Background()
	for _, outcome := range []types.ActionResultStatus{types.ActionResultRolledBack, types.ActionResultRollbackFailed} {
		store, pending := rollbackPendingStore(t)
		updated := cloneResult(pending)
		updated.Status = outcome
		updated.Evidence = append(updated.Evidence, "rollback finished")
		updated.Outbox = []types.ActionOutboxEntry{{EventID: "action-outbox:insight-feedback", Destination: "insight-feedback", Status: "pending", MaxAttempts: 5}}
		if err := store.Put(ctx, updated); err != nil {
			t.Fatal(err)
		}
		stored, err := store.GetResultByActionID(ctx, pending.ActionID)
		if err != nil {
			t.Fatal(err)
		}
		if stored.Status != outcome || len(stored.Evidence) == 0 || stored.Evidence[len(stored.Evidence)-1] != "rollback finished" {
			t.Errorf("rollback outcome %s not applied: %+v", outcome, stored)
		}
		if len(stored.Outbox) != 1 || stored.Outbox[0].Status != "delivered" {
			t.Errorf("rollback outcome %s lost outbox delivery state: %+v", outcome, stored.Outbox)
		}
		// 롤백이 끝난 뒤 늦은 결과는 다시 덮지 못한다.
		late := cloneResult(pending)
		late.Status = types.ActionResultFailed
		if err := store.Put(ctx, late); err != nil {
			t.Fatal(err)
		}
		if again, _ := store.GetResultByActionID(ctx, pending.ActionID); again.Status != outcome {
			t.Errorf("late failed overwrote %s: %s", outcome, again.Status)
		}
	}
}

func TestStoreTerminalJudgementMatchesExecutedTerminal(t *testing.T) {
	for _, status := range []types.ActionResultStatus{"", types.ActionResultPending, types.ActionResultRunning, types.ActionResultSucceeded, types.ActionResultFailed, types.ActionResultTimedOut,
		types.ActionResultRollbackNotSupported, types.ActionResultRollbackPending, types.ActionResultRolledBack, types.ActionResultRollbackFailed} {
		if executedTerminal(status) && !actionResultIsTerminal(status) {
			t.Errorf("status %q is executed-terminal but the store would let a late result overwrite it", status)
		}
	}
	if !actionResultIsTerminal(types.ActionResultRollbackPending) {
		t.Error("rollback_pending must be terminal for the store")
	}
}

func TestPutPlanRefusesLowerContextRevision(t *testing.T) {
	ctx := context.Background()
	store := NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())
	plan := testMigrationPlan()
	plan.ContextRevision = 4
	if err := store.PutPlan(ctx, plan); err != nil {
		t.Fatal(err)
	}
	higher := cloneTestPlan(plan)
	higher.ContextRevision, higher.AfterSnapshotRef = 5, "snapshot-6@1"
	if err := store.PutPlan(ctx, higher); err != nil {
		t.Fatalf("rising revision must be written: %v", err)
	}
	same := cloneTestPlan(higher)
	same.Parameters["note"] = "same revision"
	if err := store.PutPlan(ctx, same); err != nil {
		t.Fatalf("same revision must be written: %v", err)
	}
	stale := cloneTestPlan(plan)
	stale.ContextRevision, stale.AfterSnapshotRef = 4, "snapshot-12@1"
	err := store.PutPlan(ctx, stale)
	if !errors.Is(err, ErrPlanContextRevisionRegression) {
		t.Fatalf("lower revision must be refused with ErrPlanContextRevisionRegression, got %v", err)
	}
	stored, err := store.GetPlanByActionID(ctx, plan.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ContextRevision != 5 || stored.AfterSnapshotRef != "snapshot-6@1" || stringParameter(stored.Parameters, "note") != "same revision" {
		t.Fatalf("stored plan changed by refused write: %+v", stored)
	}
}

func TestGetResultByActionIDNotFoundSentinel(t *testing.T) {
	store := NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())
	if _, err := store.GetResultByActionID(context.Background(), "missing"); !errors.Is(err, ErrActionResultNotFound) {
		t.Fatalf("want ErrActionResultNotFound, got %v", err)
	}
}

// failingReadStore 는 결과 조회가 not-found 가 아닌 오류(API 장애 등)로 실패하는 저장소다.
type failingReadStore struct {
	*ConfigMapActionResultStore
}

func (s failingReadStore) GetResultByActionID(context.Context, string) (*types.ActionResultV1, error) {
	return nil, fmt.Errorf("apiserver unavailable")
}

// 종료 여부를 읽지 못하면 종결하지 않는다(fail-closed): 판정·저장·outbox 생성 없이 오류를 돌려준다.
func TestFinalizeObservedFailsClosedOnTerminalReadError(t *testing.T) {
	ctx := context.Background()
	base := NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())
	loop, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{})
	loop.Results = failingReadStore{base}
	plan := testMigrationPlan()
	running := &types.ActionResultV1{APIVersion: types.ActionAPIVersionV1, ActionID: plan.ActionID, ActionType: plan.ActionType, Target: plan.Target, TraceID: plan.TraceID, ContextID: plan.ContextID, IdempotencyKey: plan.IdempotencyKey, Status: types.ActionResultRunning, OperatorID: "migration-1", StartedAt: time.Now().UTC()}
	if _, _, err := base.Accept(ctx, plan, running); err != nil {
		t.Fatal(err)
	}
	result, err := loop.finalizeObserved(ctx, plan, running, MigrationObservation{Terminal: true, Evidence: "boom"}, types.ActionResultFailed)
	if err == nil || result != nil {
		t.Fatalf("terminal-check read error must stop finalization, got result=%+v err=%v", result, err)
	}
	stored, err := base.GetResultByActionID(ctx, plan.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != types.ActionResultRunning || len(stored.Outbox) != 0 {
		t.Fatalf("result was finalized despite the read error: %+v", stored)
	}
}
