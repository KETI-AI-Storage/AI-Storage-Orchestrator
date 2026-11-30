// Package apis는 Policy Engine이 생성한 ActionPlan의 Orchestrator 호환성을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-17
package apis

import (
	"encoding/json"
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

func TestPolicyEngineMigrationActionPlanContract(t *testing.T) {
	payload := []byte(`{
  "action_id":"migration-0123456789abcdef01234567",
  "api_version":"action.apollo.keti/v1",
  "action_type":"migration",
  "target":{"kind":"Pod","namespace":"workloads","name":"dataset-worker","node_name":"node-b"},
  "trace_id":"trace-1",
  "context_id":"context-1",
  "context_revision":3,
  "idempotency_key":"policy-uid:pod-uid:7",
  "dry_run":false,
  "parameters":{"source_node":"node-a","pvc":"dataset-pvc","cause":"tier-mismatch","target_uid":"pod-uid"}
}`)

	var plan types.ActionPlanV1
	if err := json.Unmarshal(payload, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.ActionID != "migration-0123456789abcdef01234567" || plan.ActionType != types.ActionTypeMigration ||
		plan.Target.Kind != "Pod" || plan.Target.Namespace != "workloads" || plan.Target.Name != "dataset-worker" ||
		plan.Target.NodeName != "node-b" || plan.TraceID != "trace-1" || plan.ContextID != "context-1" ||
		plan.ContextRevision != 3 || plan.IdempotencyKey != "policy-uid:pod-uid:7" || plan.DryRun {
		t.Fatalf("unexpected ActionPlan: %#v", plan)
	}
	for key, want := range map[string]string{"source_node": "node-a", "pvc": "dataset-pvc", "cause": "tier-mismatch", "target_uid": "pod-uid"} {
		if got, _ := plan.Parameters[key].(string); got != want {
			t.Fatalf("parameter %s=%q, want %q", key, got, want)
		}
	}
}
