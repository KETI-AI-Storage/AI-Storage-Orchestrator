// Package operatorfacade: 중복 종결(late pass)이 DEGRADED → rollback_pending 결과를 망가뜨리지 않는지 재현한다.
//
// 흐름: pass A(컨트롤러 sink)가 Coordinator 잠금을 쥔 채 DEGRADED 로 판정해 rollback_pending 을 저장하고,
// 그 사이 poller(pass B)는 잠금을 기다리다 pollCtx 가 만료된다. 잠금을 얻은 pass B 는 이미 저장된
// rollback_pending 을 failed 로 덮어쓰거나, outbox 를 pending 으로 되돌리거나(피드백 재전송),
// decideRollback 을 한 번 더 부르면 안 된다.
package operatorfacade

import (
	"context"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func TestLatePassDoesNotOverwriteRollbackPending(t *testing.T) {
	cases := []struct {
		name string
		// lateUsesStoredPlan 이 참이면 pass B 가 pass A 이후 저장된 plan(최신 revision)을 쓴다 —
		// CAS 가 통과해 DEGRADED 판정·decideRollback 까지 다시 가는 경로.
		// 거짓이면 poller 가 실행 시점에 쥐고 있던 plan(옛 revision)을 쓴다 — CAS 충돌로 failed 가 되는 경로.
		lateUsesStoredPlan bool
	}{
		{name: "stale poller plan (CAS conflict -> failed)", lateUsesStoredPlan: false},
		{name: "fresh stored plan (DEGRADED again -> decideRollback)", lateUsesStoredPlan: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			runner := &closedLoopRunner{observation: MigrationObservation{Terminal: true, Succeeded: true, Evidence: "Migration completed successfully"}}
			ret := &okReturn{ok: true}
			loop := guardLoop(t, degradedUsage(), runner)
			actionStore := ctxAwareActionStore{NewConfigMapActionResultStore(k8sfake.NewSimpleClientset())}
			loop.Results = actionStore
			loop.RollbackEnabled, loop.ReturnCheck = true, ret
			loop.Coordinator = &MigrationResultCoordinator{}
			loop.PollingInterval = 5 * time.Millisecond
			loop.Deadline = 80 * time.Millisecond // MIGRATION_POLL_DEADLINE 대역

			before := measuredSnapshot("snapshot-before", "node-source", 100)
			if err := loop.Snapshots.Put(ctx, before); err != nil {
				t.Fatal(err)
			}
			plan := cpuPlan()
			plan.BeforeSnapshotRef = snapshotReference(before)
			loop.captureBeforeUsage(ctx, plan) // fakeUsage 첫 호출 = 이동 전 값
			startedAt := time.Now().UTC()
			running := &types.ActionResultV1{APIVersion: types.ActionAPIVersionV1, ActionID: plan.ActionID, ActionType: plan.ActionType, Target: plan.Target, TraceID: plan.TraceID, ContextID: plan.ContextID, ContextRevision: plan.ContextRevision, IdempotencyKey: plan.IdempotencyKey, Status: types.ActionResultRunning, OperatorID: "migration-1", BeforeSnapshotRef: plan.BeforeSnapshotRef, StartedAt: startedAt}
			if _, _, err := actionStore.Accept(ctx, plan, running); err != nil {
				t.Fatal(err)
			}

			// (1) 컨트롤러 sink 가 잠금을 쥐고 있다.
			loop.Coordinator.mu.Lock()
			pollerPlan := cloneTestPlan(plan)
			lateDone := make(chan struct{})
			var lateResult *types.ActionResultV1
			var lateErr error
			start := func(p *types.ActionPlanV1) {
				go func() {
					defer close(lateDone)
					lateResult, lateErr = loop.pollAndFinalize(ctx, p, cloneResult(running))
				}()
			}
			if !c.lateUsesStoredPlan {
				start(pollerPlan)
				time.Sleep(250 * time.Millisecond) // pollCtx 만료
			}

			// (2) pass A: DEGRADED → rollback_pending 저장.
			sinkPlan, err := actionStore.GetPlanByActionID(ctx, plan.ActionID)
			if err != nil {
				t.Fatal(err)
			}
			first, err := loop.finalizeSuccess(context.WithoutCancel(ctx), sinkPlan, cloneResult(running), MigrationObservation{Terminal: true, Succeeded: true, Evidence: "Migration completed successfully", NewPodName: "pod-1-migrated"})
			if err != nil || first.Status != types.ActionResultRollbackPending || first.RollbackActionID == "" || ret.calls != 1 {
				t.Fatalf("pass A must store rollback_pending: %+v err=%v return-checks=%d", first, err, ret.calls)
			}
			// outbox worker 가 그 사이 피드백을 전달했다.
			delivered, err := actionStore.GetResultByActionID(ctx, plan.ActionID)
			if err != nil {
				t.Fatal(err)
			}
			for i := range delivered.Outbox {
				delivered.Outbox[i].Status, delivered.Outbox[i].Attempts, delivered.Outbox[i].DeliveredAt = "delivered", 1, time.Now().UTC()
			}
			if err := actionStore.Put(ctx, delivered); err != nil {
				t.Fatal(err)
			}
			if c.lateUsesStoredPlan {
				latest, err := actionStore.GetPlanByActionID(ctx, plan.ActionID)
				if err != nil {
					t.Fatal(err)
				}
				start(latest)
				time.Sleep(250 * time.Millisecond) // pollCtx 만료
			}
			loop.Coordinator.mu.Unlock()

			// (3) pass B 가 잠금을 얻는다(pollCtx 는 이미 만료).
			select {
			case <-lateDone:
			case <-time.After(10 * time.Second):
				t.Fatal("late pass did not return")
			}
			if lateErr != nil {
				t.Fatalf("late pass returned error: %v", lateErr)
			}
			if lateResult == nil || lateResult.Status != types.ActionResultRollbackPending {
				t.Errorf("late pass must return the stored rollback_pending result, got %+v", lateResult)
			}
			if ret.calls != 1 {
				t.Errorf("decideRollback ran again in the late pass: return checks %d (want 1)", ret.calls)
			}
			stored, err := actionStore.GetResultByActionID(ctx, plan.ActionID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Status != types.ActionResultRollbackPending || stored.RollbackActionID != first.RollbackActionID {
				t.Errorf("stored rollback_pending was overwritten: status=%s rollback_action=%q (want rollback_pending %q)", stored.Status, stored.RollbackActionID, first.RollbackActionID)
			}
			if len(stored.Outbox) != 2 {
				t.Errorf("outbox duplicated or lost: %d entries", len(stored.Outbox))
			}
			for _, entry := range stored.Outbox {
				if entry.Status != "delivered" {
					t.Errorf("outbox entry %s reset to %q (feedback would be resent)", entry.EventID, entry.Status)
				}
			}
		})
	}
}
