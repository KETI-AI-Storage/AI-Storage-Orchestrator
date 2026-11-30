// Package types는 기존 Operator 요청의 ActionPlan 변환을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package types

import "testing"

// TestOperatorRequestsConvertToActionPlans는 여섯 기존 요청이 올바른 ActionPlan으로 변환되는지 검증한다.
func TestOperatorRequestsConvertToActionPlans(t *testing.T) {
	meta := ActionMetadata{TraceID: "trace", ContextID: "ctx", ContextRevision: 1, IdempotencyKey: "key"}
	plans := []*ActionPlanV1{
		MigrationActionPlan(&MigrationRequest{PodName: "pod", PodNamespace: "ml", TargetNode: "node-b"}, meta),
		AutoscalingActionPlan(&AutoscalingRequest{WorkloadName: "train", WorkloadNamespace: "ml"}, meta),
		LoadbalancingActionPlan(&LoadbalancingRequest{Namespace: "ml"}, meta),
		ProvisioningActionPlan(&ProvisioningRequest{WorkloadName: "train", WorkloadNamespace: "ml"}, meta),
		PreemptionActionPlan(&PreemptionRequest{NodeName: "node-a"}, meta),
		CachingActionPlan(&CachingRequest{SourcePVC: "data", SourceNamespace: "ml"}, meta),
	}
	for _, plan := range plans {
		if plan.APIVersion != ActionAPIVersionV1 || !plan.DryRun || plan.TraceID != meta.TraceID || plan.ContextID != meta.ContextID || plan.ContextRevision != meta.ContextRevision || plan.IdempotencyKey != meta.IdempotencyKey {
			t.Fatalf("변환된 계획이 공통 식별자를 보존하지 않음: %#v", plan)
		}
		if plan.ActionType == "" || plan.Target.Kind == "" {
			t.Fatalf("변환된 계획에 action_type 또는 target이 없음: %#v", plan)
		}
	}
}

// TestCanonicalActionType는 PolicyType alias를 canonical ActionType으로 변환함을 검증한다(스펙 §5.3).
func TestCanonicalActionType(t *testing.T) {
	actionable := map[string]ActionType{
		"migration":     ActionTypeMigration,
		"scaling":       ActionTypeAutoscaling,
		"autoscaling":   ActionTypeAutoscaling,
		"provision":     ActionTypeProvisioning,
		"provisioning":  ActionTypeProvisioning,
		"cache":         ActionTypeCaching,
		"caching":       ActionTypeCaching,
		"loadbalance":   ActionTypeLoadbalancing,
		"loadbalancing": ActionTypeLoadbalancing,
		"preempt":       ActionTypePreemption,
		"preemption":    ActionTypePreemption,
	}
	for input, want := range actionable {
		got, ok, err := CanonicalActionType(input)
		if err != nil || !ok || got != want {
			t.Fatalf("CanonicalActionType(%q) = (%q,%v,%v), want (%q,true,nil)", input, got, ok, err, want)
		}
	}
	// none/빈 값은 no-action(ok=false, err=nil)
	for _, input := range []string{"none", "", "  ", "NO_ACTION"} {
		if got, ok, err := CanonicalActionType(input); ok || err != nil || got != "" {
			t.Fatalf("CanonicalActionType(%q) = (%q,%v,%v), want no-action", input, got, ok, err)
		}
	}
	// 알 수 없는 값은 error
	if _, ok, err := CanonicalActionType("bogus"); ok || err == nil {
		t.Fatalf("unknown action must error")
	}
	// 대소문자 무관
	if got, ok, _ := CanonicalActionType("Migration"); !ok || got != ActionTypeMigration {
		t.Fatalf("case-insensitive failed: %q", got)
	}
}
