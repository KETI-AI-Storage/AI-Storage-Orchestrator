package operatorfacade

import (
	"context"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/types"

	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func TestLoadbalanceRollbackMoveFindsTheMovedPodByTraceAndSubmitsARollbackPlan(t *testing.T) {
	// 옮긴 파드는 이름이 바뀌었다(a -> a-migrated-1), trace 는 같다. 출발 노드의 다른 trace 파드는 무시한다.
	kube := k8sfake.NewSimpleClientset(lbPod("a-migrated-1", "w2", traced("ta"), "data-a"), lbPod("other", "w2", traced("tz"), "data-z"))
	sub := &fakeSubmitter{results: []types.ActionResultV1{{Status: types.ActionResultSucceeded, MovedFrom: "w2", MovedTo: "w1"}}}
	m := LoadbalanceMoves{Kube: kube, Actions: sub, PollInterval: time.Millisecond, Deadline: time.Second}
	out := m.RollbackMove(context.Background(), controller.LoadbalanceRollback{JobID: "lb-1", OriginalActionID: "migration-lb-abc", TraceID: "ta",
		Namespace: "ml", PodName: "a", From: "w2", To: "w1"})
	if !out.Succeeded || out.Status != string(types.ActionResultSucceeded) {
		t.Fatalf("outcome = %+v", out)
	}
	if len(sub.plans) != 1 {
		t.Fatalf("plans = %d", len(sub.plans))
	}
	p := sub.plans[0]
	if p.Target.Name != "a-migrated-1" || p.Target.NodeName != "w1" || p.TraceID != "ta" || p.ActionType != types.ActionTypeMigration {
		t.Fatalf("plan = %+v", p)
	}
	if !isRollbackPlan(p) {
		t.Fatalf("plan must be a rollback plan (rollback_of) so the anti-oscillation guard treats it like the migration rollback: %+v", p.Parameters)
	}
	for k, want := range map[string]string{"source_node": "w2", "pvc": "data-a", "cause": rollbackCause, paramRollbackOf: "migration-lb-abc", "loadbalancing_id": "lb-1"} {
		if got, _ := p.Parameters[k].(string); got != want {
			t.Fatalf("param %s = %q, want %q", k, got, want)
		}
	}
	if p.ActionID != rollbackActionID("migration-lb-abc") {
		t.Fatalf("action id %s", p.ActionID)
	}
	if err := validateMigrationPlan(p); err != nil {
		t.Fatalf("rollback plan not accepted by the migration closed loop: %v", err)
	}
}

func TestLoadbalanceRollbackMoveWithoutMovedPodIsNotSubmitted(t *testing.T) {
	kube := k8sfake.NewSimpleClientset(lbPod("a-migrated-1", "w3", traced("ta"), "data-a"))
	sub := &fakeSubmitter{}
	m := LoadbalanceMoves{Kube: kube, Actions: sub, PollInterval: time.Millisecond, Deadline: time.Second}
	out := m.RollbackMove(context.Background(), controller.LoadbalanceRollback{OriginalActionID: "migration-lb-abc", TraceID: "ta", Namespace: "ml", PodName: "a", From: "w2", To: "w1"})
	if out.Succeeded || out.Status != "skipped" || !strings.Contains(out.Reason, "trace ta") || len(sub.plans) != 0 {
		t.Fatalf("outcome = %+v plans=%d", out, len(sub.plans))
	}
	out = m.RollbackMove(context.Background(), controller.LoadbalanceRollback{TraceID: "ta", Namespace: "ml", PodName: "a", From: "w3", To: "w1"})
	if out.Succeeded || !strings.Contains(out.Reason, "original move action id") || len(sub.plans) != 0 {
		t.Fatalf("no original action id must not submit: %+v", out)
	}
}

func TestLoadbalanceMoveOutcomeCarriesActualNodes(t *testing.T) {
	kube := k8sfake.NewSimpleClientset(lbPod("a", "w1", traced("ta"), "data-a"))
	sub := &fakeSubmitter{results: []types.ActionResultV1{{Status: types.ActionResultSucceeded, MovedTo: "w3", MovedFrom: "w1"}}}
	m := LoadbalanceMoves{Kube: kube, Actions: sub, PollInterval: time.Millisecond, Deadline: time.Second}
	out := m.ExecuteMove(context.Background(), controller.LoadbalanceMove{JobID: "lb-1", Cycle: 1,
		Plan: types.MigrationPlan{PodName: "a", PodNamespace: "ml", SourceNode: "w1", TargetNode: "w2"}})
	if out.Namespace != "ml" || out.PodName != "a" || out.From != "w1" || out.To != "w3" {
		t.Fatalf("outcome = %+v, want ml/a w1 -> w3 (actual destination after same-rack fallback)", out)
	}
}
