// Package operatorfacade는 ActionPlan dry-run facade 동작을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package operatorfacade

import (
	"context"
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

func validPlan(actionType types.ActionType, target types.ActionTarget, key string) *types.ActionPlanV1 {
	return &types.ActionPlanV1{APIVersion: types.ActionAPIVersionV1, ActionType: actionType, Target: target, TraceID: "trace-1", ContextID: "ctx-1", ContextRevision: 1, IdempotencyKey: key, DryRun: true}
}

// TestDryRunSupportsSixActions는 지원하는 여섯 Action의 dry-run 검증을 확인한다.
func TestDryRunSupportsSixActions(t *testing.T) {
	plans := []*types.ActionPlanV1{
		validPlan(types.ActionTypeMigration, types.ActionTarget{Kind: "Pod", Namespace: "ml", Name: "pod"}, "migration"),
		validPlan(types.ActionTypeAutoscaling, types.ActionTarget{Kind: "Workload", Namespace: "ml", Name: "train"}, "autoscaling"),
		validPlan(types.ActionTypeLoadbalancing, types.ActionTarget{Kind: "Cluster"}, "loadbalancing"),
		validPlan(types.ActionTypeProvisioning, types.ActionTarget{Kind: "Workload", Namespace: "ml", Name: "train"}, "provisioning"),
		validPlan(types.ActionTypePreemption, types.ActionTarget{Kind: "Node", NodeName: "node-a"}, "preemption"),
		validPlan(types.ActionTypeCaching, types.ActionTarget{Kind: "PersistentVolumeClaim", Namespace: "ml", Name: "data"}, "caching"),
	}
	facade := NewFacade()
	for _, plan := range plans {
		if result := facade.DryRun(plan); result.Status != types.ActionResultValidated {
			t.Fatalf("%s 결과 상태 = %s, evidence=%v", plan.ActionType, result.Status, result.Evidence)
		}
	}
}

// TestDryRunRejectsUnsupportedTargetAndExecution은 지원하지 않는 Action, 잘못된 대상, 실행 요청을 거부하는지 검증한다.
func TestDryRunRejectsUnsupportedTargetAndExecution(t *testing.T) {
	facade := NewFacade()
	if result := facade.DryRun(validPlan("unknown", types.ActionTarget{Kind: "Pod", Namespace: "ml", Name: "pod"}, "unknown")); result.Status != types.ActionResultRejected {
		t.Fatalf("지원하지 않는 Action 상태 = %s", result.Status)
	}
	if result := facade.DryRun(validPlan(types.ActionTypeMigration, types.ActionTarget{Kind: "Pod", Namespace: "ml"}, "invalid-target")); result.Status != types.ActionResultRejected {
		t.Fatalf("잘못된 target 상태 = %s", result.Status)
	}
	plan := validPlan(types.ActionTypeMigration, types.ActionTarget{Kind: "Pod", Namespace: "ml", Name: "pod"}, "execute")
	plan.DryRun = false
	if result := facade.DryRun(plan); result.Status != types.ActionResultExecutionDisabled {
		t.Fatalf("실행 요청 상태 = %s", result.Status)
	}
}

// TestDryRunDetectsDuplicateAndPreservesContext는 중복 키와 Context 참조 반환을 검증한다.
func TestDryRunDetectsDuplicateAndPreservesContext(t *testing.T) {
	facade := NewFacade()
	plan := validPlan(types.ActionTypeCaching, types.ActionTarget{Kind: "PersistentVolumeClaim", Namespace: "ml", Name: "data"}, "duplicate")
	first := facade.DryRun(plan)
	if first.ContextID != "ctx-1" || first.ContextRevision != 1 {
		t.Fatalf("Context 참조 = %s/%d", first.ContextID, first.ContextRevision)
	}
	if duplicate := facade.DryRun(plan); duplicate.Status != types.ActionResultDuplicate {
		t.Fatalf("중복 상태 = %s", duplicate.Status)
	}
}

// TestExecuteRejectsNonMigrationExecutionInPhase1은 1차 범위에서 Migration 외 action의 dry_run=false 실행을
// ACTION_NOT_ENABLED_IN_PHASE1로 거부함을 검증한다(스펙 §5.6/§17).
func TestExecuteRejectsNonMigrationExecutionInPhase1(t *testing.T) {
	facade := NewFacade()
	plan := validPlan(types.ActionTypeAutoscaling, types.ActionTarget{Kind: "Workload", Namespace: "ml", Name: "train"}, "phase1")
	plan.DryRun = false
	result, err := facade.Execute(context.Background(), plan)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != types.ActionResultExecutionDisabled {
		t.Fatalf("status = %s, want execution_disabled", result.Status)
	}
	if result.Error != "ACTION_NOT_ENABLED_IN_PHASE1" {
		t.Fatalf("error = %q, want ACTION_NOT_ENABLED_IN_PHASE1", result.Error)
	}
}

// TestExecuteNonMigrationDryRunValidates은 dry_run=true 비-migration action이 validate로 통과함을 검증한다.
func TestExecuteNonMigrationDryRunValidates(t *testing.T) {
	facade := NewFacade()
	plan := validPlan(types.ActionTypeProvisioning, types.ActionTarget{Kind: "Workload", Namespace: "ml", Name: "train"}, "phase1-dryrun")
	result, err := facade.Execute(context.Background(), plan)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Status != types.ActionResultValidated {
		t.Fatalf("status = %s, want validated", result.Status)
	}
}

// TestDiagnosisInputFromPlanMapsTierParams는 plan 파라미터에서 tier 증거를 정직하게 매핑함을 검증한다(P6-7 연계).
func TestDiagnosisInputFromPlanMapsTierParams(t *testing.T) {
	plan := &types.ActionPlanV1{Parameters: map[string]interface{}{"current_tier": "HDD", "required_tier": "NVME"}}
	in := diagnosisInputFromPlan(plan)
	if in.CurrentTier != "HDD" || in.RecommendedTier != "NVME" {
		t.Fatalf("tier mapping = %#v", in)
	}
	// data_locality/stage_transfer는 실측 증거가 없으므로 채우지 않는다(날조 금지).
	if in.DataLocalityLost.Value != nil || in.StageTransferBytes.Value != nil {
		t.Fatalf("must not fabricate locality/stage evidence: %#v", in)
	}
}
