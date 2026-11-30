// Package types는 StageExecutionPlanV1 계약(버전 식별자·직렬화 호환성)을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-22
package types

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestStageExecutionPlanAPIVersionConst는 확정된 버전 식별자 값을 고정한다.
func TestStageExecutionPlanAPIVersionConst(t *testing.T) {
	if StageExecutionPlanAPIVersionV1 != "context.apollo.keti/stage-plan/v1" {
		t.Fatalf("unexpected api_version const: %q", StageExecutionPlanAPIVersionV1)
	}
}

// TestStageExecutionPlanMarshalsAPIVersion은 api_version이 설정되면 JSON에 나타남을 검증한다.
func TestStageExecutionPlanMarshalsAPIVersion(t *testing.T) {
	plan := StageExecutionPlan{APIVersion: StageExecutionPlanAPIVersionV1, RunID: "prep-4417", TargetStage: "decode", Kind: "Workflow"}
	payload, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(payload), "\"api_version\":\"context.apollo.keti/stage-plan/v1\"") {
		t.Fatalf("api_version not serialized: %s", payload)
	}
}

// TestStageExecutionPlanUnmarshalWithoutAPIVersion은 구 producer(무버전) JSON도 오류 없이 디코드됨을 검증한다(하위호환).
func TestStageExecutionPlanUnmarshalWithoutAPIVersion(t *testing.T) {
	legacy := `{"run_id":"prep-4417","target_stage":"decode","kind":"Workflow"}`
	var plan StageExecutionPlan
	if err := json.Unmarshal([]byte(legacy), &plan); err != nil {
		t.Fatalf("unmarshal legacy: %v", err)
	}
	if plan.APIVersion != "" {
		t.Fatalf("expected empty api_version for legacy payload, got %q", plan.APIVersion)
	}
	if plan.RunID != "prep-4417" {
		t.Fatalf("run_id lost: %q", plan.RunID)
	}
}
