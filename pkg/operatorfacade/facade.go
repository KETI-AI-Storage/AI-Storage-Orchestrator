// Package operatorfacade는 ActionPlan dry-run 검증 facade를 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package operatorfacade

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// Facade는 실제 실행을 막고 ActionPlan dry-run만 검증하는 Operator 경계다.
type Facade struct {
	mu        sync.Mutex
	results   map[string]*types.ActionResultV1
	migration *MigrationClosedLoop
}

// Submit은 Migration을 영속 pending 상태로 접수하고 실행 완료를 기다리지 않는다.
func (f *Facade) Submit(ctx context.Context, plan *types.ActionPlanV1) (*types.ActionResultV1, error) {
	if plan == nil || plan.ActionType != types.ActionTypeMigration || f == nil || f.migration == nil {
		return f.Execute(ctx, plan)
	}
	if err := validateMigrationPlan(plan); err != nil {
		return nil, err
	}
	store, ok := f.migration.Results.(*ConfigMapActionResultStore)
	if !ok {
		return nil, fmt.Errorf("durable ConfigMap action store is not configured")
	}
	result, _, err := store.Accept(ctx, plan, pendingResultFor(plan, time.Now()))
	return result, err
}

// NewFacade는 빈 idempotency 기록을 가진 facade를 생성한다.
func NewFacade() *Facade {
	return &Facade{results: make(map[string]*types.ActionResultV1)}
}

// NewFacadeWithMigrationClosedLoop는 Migration 실행 후보를 주입한 공통 Action facade를 생성한다.
func NewFacadeWithMigrationClosedLoop(loop MigrationClosedLoop) *Facade {
	return &Facade{results: make(map[string]*types.ActionResultV1), migration: &loop}
}

// Execute는 Migration만 공통 실행 경로로 전달한다. 1차 범위에서 Migration 외 action의 실제 실행
// (dry_run=false)은 ACTION_NOT_ENABLED_IN_PHASE1로 거부하고, dry_run=true는 validate로 처리한다(스펙 §5.6/§17).
func (f *Facade) Execute(ctx context.Context, plan *types.ActionPlanV1) (*types.ActionResultV1, error) {
	if plan != nil && plan.ActionType == types.ActionTypeMigration && f.migration != nil {
		return f.migration.Execute(ctx, plan)
	}
	if plan != nil && plan.ActionType != types.ActionTypeMigration && !plan.DryRun {
		if err := validatePlan(plan); err != nil {
			return rejectedResult(plan, err.Error()), nil
		}
		result := resultFor(plan, types.ActionResultExecutionDisabled, "ACTION_NOT_ENABLED_IN_PHASE1")
		result.Error = "ACTION_NOT_ENABLED_IN_PHASE1"
		return result, nil
	}
	return f.DryRun(plan), nil
}

// GetAction은 action_id로 영속 ActionPlan을 조회한다.
func (f *Facade) GetAction(ctx context.Context, actionID string) (*types.ActionPlanV1, error) {
	if f == nil || f.migration == nil {
		return nil, fmt.Errorf("persistent action store is not configured")
	}
	store, ok := f.migration.Results.(PersistentActionStore)
	if !ok {
		return nil, fmt.Errorf("persistent action store is not configured")
	}
	return store.GetPlanByActionID(ctx, actionID)
}

// GetActionByIdempotencyKey는 idempotency_key로 영속 ActionPlan을 조회한다.
func (f *Facade) GetActionByIdempotencyKey(ctx context.Context, key string) (*types.ActionPlanV1, error) {
	if f == nil || f.migration == nil {
		return nil, fmt.Errorf("persistent action store is not configured")
	}
	store, ok := f.migration.Results.(PersistentActionStore)
	if !ok {
		return nil, fmt.Errorf("persistent action store is not configured")
	}
	return store.GetPlanByIdempotencyKey(ctx, key)
}

// GetActionResult은 action_id로 영속 ActionResult를 조회한다.
func (f *Facade) GetActionResult(ctx context.Context, actionID string) (*types.ActionResultV1, error) {
	if f == nil || f.migration == nil {
		return nil, fmt.Errorf("persistent action store is not configured")
	}
	store, ok := f.migration.Results.(PersistentActionStore)
	if !ok {
		return nil, fmt.Errorf("persistent action store is not configured")
	}
	return store.GetResultByActionID(ctx, actionID)
}

// GetActionResultByIdempotencyKey는 idempotency_key로 기존 결과를 조회한다.
func (f *Facade) GetActionResultByIdempotencyKey(ctx context.Context, key string) (*types.ActionResultV1, error) {
	if f == nil || f.migration == nil || f.migration.Results == nil {
		return nil, fmt.Errorf("persistent action store is not configured")
	}
	return f.migration.Results.GetByIdempotencyKey(ctx, key)
}

// DryRun은 ActionPlan을 검증하고 실행 없이 ActionResult를 반환한다.
func (f *Facade) DryRun(plan *types.ActionPlanV1) *types.ActionResultV1 {
	if plan == nil {
		return rejectedResult(nil, "action plan is required")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if previous, exists := f.results[plan.IdempotencyKey]; exists && strings.TrimSpace(plan.IdempotencyKey) != "" {
		result := cloneResult(previous)
		result.Status = types.ActionResultDuplicate
		result.Evidence = append(result.Evidence, "idempotency_key was already processed")
		return result
	}
	if err := validatePlan(plan); err != nil {
		return rejectedResult(plan, err.Error())
	}
	if !plan.DryRun {
		return resultFor(plan, types.ActionResultExecutionDisabled, "actual execution is disabled; set dry_run=true")
	}
	result := resultFor(plan, types.ActionResultValidated, "plan validation passed; actual execution is disabled")
	f.results[plan.IdempotencyKey] = cloneResult(result)
	return result
}

func validatePlan(plan *types.ActionPlanV1) error {
	if plan.APIVersion != types.ActionAPIVersionV1 {
		return fmt.Errorf("unsupported api_version")
	}
	if strings.TrimSpace(plan.TraceID) == "" || strings.TrimSpace(plan.ContextID) == "" || plan.ContextRevision < 1 || strings.TrimSpace(plan.IdempotencyKey) == "" {
		return fmt.Errorf("trace_id, context_id, context_revision, and idempotency_key are required")
	}
	if strings.TrimSpace(plan.Target.Kind) == "" {
		return fmt.Errorf("target.kind is required")
	}
	switch plan.ActionType {
	case types.ActionTypeMigration, types.ActionTypeAutoscaling, types.ActionTypeProvisioning, types.ActionTypeCaching:
		if strings.TrimSpace(plan.Target.Namespace) == "" || strings.TrimSpace(plan.Target.Name) == "" {
			return fmt.Errorf("target.namespace and target.name are required for %s", plan.ActionType)
		}
	case types.ActionTypeLoadbalancing:
		if !strings.EqualFold(plan.Target.Kind, "Cluster") {
			return fmt.Errorf("target.kind must be Cluster for loadbalancing")
		}
	case types.ActionTypePreemption:
		if !strings.EqualFold(plan.Target.Kind, "Node") || strings.TrimSpace(plan.Target.NodeName) == "" {
			return fmt.Errorf("target.kind=Node and target.node_name are required for preemption")
		}
	default:
		return fmt.Errorf("unsupported action_type: %s", plan.ActionType)
	}
	return nil
}

func rejectedResult(plan *types.ActionPlanV1, reason string) *types.ActionResultV1 {
	return resultFor(plan, types.ActionResultRejected, reason)
}

func resultFor(plan *types.ActionPlanV1, status types.ActionResultStatus, evidence string) *types.ActionResultV1 {
	result := &types.ActionResultV1{APIVersion: types.ActionAPIVersionV1, Status: status, Result: map[string]interface{}{"execution_enabled": false}, Evidence: []string{evidence}}
	if plan != nil {
		result.ActionID = plan.ActionID
		result.ActionType = plan.ActionType
		result.Target = plan.Target
		result.TraceID = plan.TraceID
		result.ContextID = plan.ContextID
		result.ContextRevision = plan.ContextRevision
		result.IdempotencyKey = plan.IdempotencyKey
		result.DryRun = plan.DryRun
	}
	return result
}

func cloneResult(result *types.ActionResultV1) *types.ActionResultV1 {
	if result == nil {
		return nil
	}
	copied := *result
	copied.Evidence = append([]string(nil), result.Evidence...)
	copied.Outbox = append([]types.ActionOutboxEntry(nil), result.Outbox...)
	if result.Effect.ThroughputDeltaRatio != nil {
		value := *result.Effect.ThroughputDeltaRatio
		copied.Effect.ThroughputDeltaRatio = &value
	}
	copied.Result = make(map[string]interface{}, len(result.Result))
	for key, value := range result.Result {
		copied.Result[key] = value
	}
	return &copied
}
