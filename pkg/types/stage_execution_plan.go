// Package types는 StageExecutionPlan 조회 응답 타입을 정의한다.
//
// Author: 미정 <unknown>
// Created: 2026-06-16
package types

import "time"

// StageExecutionPlanAPIVersionV1은 StageExecutionPlan 계약의 버전 식별자다.
// 하위호환 전환기 동안 필드는 omitempty로 두고, producer가 값을 채우면 JSON에 나타난다.
const StageExecutionPlanAPIVersionV1 = "context.apollo.keti/stage-plan/v1"

// StageExecutionPlan은 run_id와 target_stage 기준으로 조회되는 주입 계획이다.
type StageExecutionPlan struct {
	APIVersion string `json:"api_version,omitempty"`

	Namespace string `json:"namespace,omitempty"`
	RunID     string `json:"run_id"`

	TargetStage string `json:"target_stage"`
	Kind        string `json:"kind"`

	ResourceRequests   map[string]string      `json:"resource_requests,omitempty"`
	SchedulerName      string                 `json:"scheduler_name,omitempty"`
	NodeSelector       map[string]string      `json:"node_selector,omitempty"`
	Affinity           map[string]interface{} `json:"affinity,omitempty"`
	QueueLabel         string                 `json:"queue_label,omitempty"`
	StorageAnnotations map[string]string      `json:"storage_annotations,omitempty"`
	PolicyAnnotations  map[string]string      `json:"policy_annotations,omitempty"`
	ContextID          string                 `json:"context_id,omitempty"`
	ContextRevision    int64                  `json:"context_revision,omitempty"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}
