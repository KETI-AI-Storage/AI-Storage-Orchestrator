// Package types는 ActionPlan과 ActionResult 공통 계약 모델을 정의한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package types

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const ActionAPIVersionV1 = "action.apollo.keti/v1"

// CanonicalActionType은 PolicyType alias를 canonical ActionType으로 변환한다(스펙 §5.3).
// none/빈 값은 ("", false, nil)로 "실행 없음(NO_ACTION)"을 뜻하고, 알 수 없는 값은 error다.
func CanonicalActionType(input string) (ActionType, bool, error) {
	switch strings.ToLower(strings.TrimSpace(input)) {
	case "migration":
		return ActionTypeMigration, true, nil
	case "scaling", "autoscaling":
		return ActionTypeAutoscaling, true, nil
	case "provision", "provisioning":
		return ActionTypeProvisioning, true, nil
	case "cache", "caching":
		return ActionTypeCaching, true, nil
	case "loadbalance", "loadbalancing":
		return ActionTypeLoadbalancing, true, nil
	case "preempt", "preemption":
		return ActionTypePreemption, true, nil
	case "", "none", "no_action":
		return "", false, nil
	default:
		return "", false, fmt.Errorf("unknown action type or alias: %q", input)
	}
}

type ActionType string

const (
	ActionTypeMigration     ActionType = "migration"
	ActionTypeAutoscaling   ActionType = "autoscaling"
	ActionTypeLoadbalancing ActionType = "loadbalancing"
	ActionTypeProvisioning  ActionType = "provisioning"
	ActionTypePreemption    ActionType = "preemption"
	ActionTypeCaching       ActionType = "caching"
)

// ActionTarget은 ActionPlan이 적용될 Kubernetes 대상이다.
type ActionTarget struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	NodeName  string `json:"node_name,omitempty"`
}

// ActionPlanV1은 Operator facade에 전달하는 실행 전 검증 계획이다.
type ActionPlanV1 struct {
	ActionID          string                 `json:"action_id,omitempty"`
	APIVersion        string                 `json:"api_version"`
	ActionType        ActionType             `json:"action_type"`
	Target            ActionTarget           `json:"target"`
	TraceID           string                 `json:"trace_id"`
	ContextID         string                 `json:"context_id"`
	ContextRevision   int64                  `json:"context_revision"`
	IdempotencyKey    string                 `json:"idempotency_key"`
	DryRun            bool                   `json:"dry_run"`
	Parameters        map[string]interface{} `json:"parameters,omitempty"`
	BeforeSnapshotRef string                 `json:"before_snapshot_ref,omitempty"`
	AfterSnapshotRef  string                 `json:"after_snapshot_ref,omitempty"`
}

// ActionResultV1은 ActionPlan 검증 또는 실행 결과를 표현한다.
type ActionResultV1 struct {
	ActionID          string                 `json:"action_id,omitempty"`
	OperatorID        string                 `json:"operator_id,omitempty"`
	APIVersion        string                 `json:"api_version"`
	ActionType        ActionType             `json:"action_type"`
	Target            ActionTarget           `json:"target"`
	TraceID           string                 `json:"trace_id"`
	ContextID         string                 `json:"context_id"`
	ContextRevision   int64                  `json:"context_revision"`
	IdempotencyKey    string                 `json:"idempotency_key"`
	DryRun            bool                   `json:"dry_run"`
	Status            ActionResultStatus     `json:"status"`
	Result            map[string]interface{} `json:"result"`
	Evidence          []string               `json:"evidence"`
	BeforeSnapshotRef string                 `json:"before_snapshot_ref,omitempty"`
	AfterSnapshotRef  string                 `json:"after_snapshot_ref,omitempty"`
	RollbackRequired  bool                   `json:"rollback_required"`
	Effect            ActionEffect           `json:"effect"`
	// Verification은 실행 결과의 효과가 실측으로 확인됐는지(verified) 아닌지(unverified)다.
	// 측정 실패는 실행 실패가 아니다 — 성공했지만 효과 미확인이면 unverified + 사유로 구분한다(v2.9).
	Verification       string              `json:"verification,omitempty"`
	VerificationReason string              `json:"verification_reason,omitempty"`
	CooldownKey        string              `json:"cooldown_key,omitempty"`
	CooldownUntil      time.Time           `json:"cooldown_until,omitempty"`
	Outbox             []ActionOutboxEntry `json:"outbox,omitempty"`
	Error              string              `json:"error,omitempty"`
	StartedAt          time.Time           `json:"started_at,omitempty"`
	CompletedAt        time.Time           `json:"completed_at,omitempty"`
	// v2.12 안티 진동·롤백: 워크로드 키(trace), 이동 출발/도착 노드, 동결 기한, 롤백 연결.
	WorkloadKey      string    `json:"workload_key,omitempty"`
	MovedFrom        string    `json:"moved_from,omitempty"`
	MovedTo          string    `json:"moved_to,omitempty"`
	FrozenUntil      time.Time `json:"frozen_until,omitempty"`
	RollbackActionID string    `json:"rollback_action_id,omitempty"`
	RollbackOf       string    `json:"rollback_of,omitempty"`
}

type ActionResultStatus string

const (
	VerificationVerified   = "verified"
	VerificationUnverified = "unverified"
)

const (
	ActionResultValidated            ActionResultStatus = "validated"
	ActionResultRejected             ActionResultStatus = "rejected"
	ActionResultDuplicate            ActionResultStatus = "duplicate"
	ActionResultExecutionDisabled    ActionResultStatus = "execution_disabled"
	ActionResultSucceeded            ActionResultStatus = "succeeded"
	ActionResultFailed               ActionResultStatus = "failed"
	ActionResultTimedOut             ActionResultStatus = "timed_out"
	ActionResultCooldown             ActionResultStatus = "cooldown"
	ActionResultRollbackNotSupported ActionResultStatus = "rollback_not_supported"
	// v2.12: DEGRADED 뒤 역이동을 접수함(진행 중) / 역이동 완료 / 역이동 불가·실패.
	ActionResultRollbackPending ActionResultStatus = "rollback_pending"
	ActionResultRolledBack      ActionResultStatus = "rolled_back"
	ActionResultRollbackFailed  ActionResultStatus = "rollback_failed"
	// v2.13 bundle 1: operator 롤백을 하지 않음 — 되돌리면 안 되는 상태(예: 파드가 쓰는 claim)라 사유와 함께 건너뜀.
	ActionResultRollbackSkipped ActionResultStatus = "rollback_skipped"
	ActionResultPending         ActionResultStatus = "pending"
	ActionResultRunning         ActionResultStatus = "running"
)

// ActionEffect는 실행 전후 Snapshot 비교 결과를 표현한다.
type ActionEffect struct {
	Classification       string   `json:"classification"`
	ThroughputDeltaRatio *float64 `json:"throughput_delta_ratio,omitempty"`
	// v2.9: 판정 근거 — 전/후 처리량(read+write bytes/s), 출처, UNKNOWN 사유.
	BeforeThroughputBPS *float64 `json:"before_throughput_bps,omitempty"`
	AfterThroughputBPS  *float64 `json:"after_throughput_bps,omitempty"`
	Source              string   `json:"source,omitempty"`
	Reason              string   `json:"reason,omitempty"`
	// v2.12: 판정 근거 종류(resource_relief | io_throughput | unmeasured)와 자원 해소 판정 값.
	Basis                  string   `json:"basis,omitempty"`
	BeforeSourcePct        *float64 `json:"before_source_pct,omitempty"`
	AfterSourcePct         *float64 `json:"after_source_pct,omitempty"`
	SourceReliefPoints     *float64 `json:"source_relief_points,omitempty"`
	BeforeWorkloadCPUMilli *float64 `json:"before_workload_cpu_m,omitempty"`
	AfterWorkloadCPUMilli  *float64 `json:"after_workload_cpu_m,omitempty"`
	ProgressDeltaRatio     *float64 `json:"progress_delta_ratio,omitempty"`
	// v2.13 item 6: 진행 판정 근거(progress_rate = 워크로드 처리율 samples/s | pod_cpu_proxy = 파드 CPU 대리 지표)와 DPE(처리율 / 측정 CPU 코어)
	ProgressBasis             string   `json:"progress_basis,omitempty"`
	BeforeRate                *float64 `json:"before_rate_samples_per_sec,omitempty"`
	AfterRate                 *float64 `json:"after_rate_samples_per_sec,omitempty"`
	BeforeDPE                 *float64 `json:"before_dpe_samples_per_core_sec,omitempty"`
	AfterDPE                  *float64 `json:"after_dpe_samples_per_core_sec,omitempty"`
	ProgressUnavailableReason string   `json:"progress_unavailable_reason,omitempty"`
	// Report 는 v2.13 보고서 규칙 판정 근거다(legacy 판정이면 없다).
	Report *ReportJudgement `json:"report,omitempty"`
}

// ActionOutboxEntry는 외부 feedback 전달 전까지 ActionResult와 함께 보존되는 이벤트다.
type ActionOutboxEntry struct {
	EventID       string    `json:"event_id"`
	Destination   string    `json:"destination"`
	Payload       string    `json:"payload"`
	CreatedAt     time.Time `json:"created_at"`
	Attempts      int       `json:"attempts"`
	MaxAttempts   int       `json:"max_attempts"`
	NextAttemptAt time.Time `json:"next_attempt_at"`
	LastError     string    `json:"last_error,omitempty"`
	Status        string    `json:"status"`
	DeliveredAt   time.Time `json:"delivered_at,omitempty"`
}

// ActionMetadata는 기존 Operator 요청을 ActionPlan으로 변환할 때 전달하는 공통 식별자다.
type ActionMetadata struct {
	TraceID         string
	ContextID       string
	ContextRevision int64
	IdempotencyKey  string
}

// MigrationActionPlan은 MigrationRequest를 dry-run ActionPlan으로 변환한다.
func MigrationActionPlan(req *MigrationRequest, meta ActionMetadata) *ActionPlanV1 {
	if req == nil {
		return baseActionPlan(ActionTypeMigration, ActionTarget{}, meta, nil)
	}
	return baseActionPlan(ActionTypeMigration, ActionTarget{Kind: "Pod", Namespace: req.PodNamespace, Name: req.PodName, NodeName: req.TargetNode}, meta, requestParameters(req))
}

// AutoscalingActionPlan은 AutoscalingRequest를 dry-run ActionPlan으로 변환한다.
func AutoscalingActionPlan(req *AutoscalingRequest, meta ActionMetadata) *ActionPlanV1 {
	if req == nil {
		return baseActionPlan(ActionTypeAutoscaling, ActionTarget{}, meta, nil)
	}
	return baseActionPlan(ActionTypeAutoscaling, ActionTarget{Kind: "Workload", Namespace: req.WorkloadNamespace, Name: req.WorkloadName}, meta, requestParameters(req))
}

// LoadbalancingActionPlan은 LoadbalancingRequest를 dry-run ActionPlan으로 변환한다.
func LoadbalancingActionPlan(req *LoadbalancingRequest, meta ActionMetadata) *ActionPlanV1 {
	if req == nil {
		return baseActionPlan(ActionTypeLoadbalancing, ActionTarget{}, meta, nil)
	}
	return baseActionPlan(ActionTypeLoadbalancing, ActionTarget{Kind: "Cluster", Namespace: req.Namespace}, meta, requestParameters(req))
}

// ProvisioningActionPlan은 ProvisioningRequest를 dry-run ActionPlan으로 변환한다.
func ProvisioningActionPlan(req *ProvisioningRequest, meta ActionMetadata) *ActionPlanV1 {
	if req == nil {
		return baseActionPlan(ActionTypeProvisioning, ActionTarget{}, meta, nil)
	}
	return baseActionPlan(ActionTypeProvisioning, ActionTarget{Kind: "Workload", Namespace: req.WorkloadNamespace, Name: req.WorkloadName}, meta, requestParameters(req))
}

// PreemptionActionPlan은 PreemptionRequest를 dry-run ActionPlan으로 변환한다.
func PreemptionActionPlan(req *PreemptionRequest, meta ActionMetadata) *ActionPlanV1 {
	if req == nil {
		return baseActionPlan(ActionTypePreemption, ActionTarget{}, meta, nil)
	}
	return baseActionPlan(ActionTypePreemption, ActionTarget{Kind: "Node", Namespace: req.Namespace, NodeName: req.NodeName}, meta, requestParameters(req))
}

// CachingActionPlan은 CachingRequest를 dry-run ActionPlan으로 변환한다.
func CachingActionPlan(req *CachingRequest, meta ActionMetadata) *ActionPlanV1 {
	if req == nil {
		return baseActionPlan(ActionTypeCaching, ActionTarget{}, meta, nil)
	}
	return baseActionPlan(ActionTypeCaching, ActionTarget{Kind: "PersistentVolumeClaim", Namespace: req.SourceNamespace, Name: req.SourcePVC}, meta, requestParameters(req))
}

func baseActionPlan(actionType ActionType, target ActionTarget, meta ActionMetadata, parameters map[string]interface{}) *ActionPlanV1 {
	return &ActionPlanV1{APIVersion: ActionAPIVersionV1, ActionType: actionType, Target: target, TraceID: meta.TraceID, ContextID: meta.ContextID, ContextRevision: meta.ContextRevision, IdempotencyKey: meta.IdempotencyKey, DryRun: true, Parameters: parameters}
}

func requestParameters(value interface{}) map[string]interface{} {
	payload, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	parameters := map[string]interface{}{}
	if json.Unmarshal(payload, &parameters) != nil {
		return nil
	}
	return parameters
}
