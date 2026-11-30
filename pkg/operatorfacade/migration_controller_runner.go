// Package operatorfacade는 기존 MigrationController를 공통 Action 실행 경로에 연결한다.
//
// Author: 미정 <미정>
// Created: 2026-09-07
package operatorfacade

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// MigrationControllerClient는 기존 MigrationController의 필요한 API만 추상화한다.
type MigrationControllerClient interface {
	StartMigration(req *types.MigrationRequest) (*types.MigrationResponse, error)
	GetMigrationStatus(migrationID string) (*types.MigrationResponse, error)
}

type actionAwareMigrationController interface {
	StartMigrationForAction(req *types.MigrationRequest, plan *types.ActionPlanV1) (*types.MigrationResponse, error)
	RecordActionResult(ctx context.Context, migrationID string, result *types.ActionResultV1) error
}

// ControllerMigrationRunner는 ActionPlan을 기존 MigrationRequest로 변환한다.
type ControllerMigrationRunner struct {
	Controller MigrationControllerClient
	Timeout    time.Duration
}

// Execute는 기존 MigrationController에 MigrationRequest를 전달한다.
func (r ControllerMigrationRunner) Execute(_ context.Context, plan *types.ActionPlanV1) (string, error) {
	if r.Controller == nil {
		return "", fmt.Errorf("migration controller is not configured")
	}
	timeoutSeconds := 0
	if r.Timeout > 0 {
		timeoutSeconds = int((r.Timeout + time.Second - 1) / time.Second)
	}
	request := &types.MigrationRequest{PodName: plan.Target.Name, PodNamespace: plan.Target.Namespace, SourceNode: sourceNode(plan), TargetNode: plan.Target.NodeName, PreservePV: true, Timeout: timeoutSeconds, PolicyAnnotations: policyAnnotationsForPlan(plan)}
	var response *types.MigrationResponse
	var err error
	if controller, ok := r.Controller.(actionAwareMigrationController); ok {
		response, err = controller.StartMigrationForAction(request, plan)
	} else {
		response, err = r.Controller.StartMigration(request)
	}
	if err != nil {
		return "", err
	}
	return response.MigrationID, nil
}

// policyAnnotationsForPlan은 P4~P7 추적 연속성을 위해 trace_id/context_id를 PolicyAnnotations에
// 실어 보낸다. migration.go의 createOptimizedPod가 이를 optimized pod의 metadata.annotations에
// 병합한다.
func policyAnnotationsForPlan(plan *types.ActionPlanV1) map[string]string {
	if plan == nil {
		return nil
	}
	annotations := map[string]string{}
	if strings.TrimSpace(plan.TraceID) != "" {
		annotations["keti.apollo/trace-id"] = plan.TraceID
	}
	if strings.TrimSpace(plan.ContextID) != "" {
		annotations["keti.apollo/context-id"] = plan.ContextID
	}
	if len(annotations) == 0 {
		return nil
	}
	return annotations
}

// RecordActionResult는 공통 결과를 연결된 Migration 실행 레코드에 미러링한다.
func (r ControllerMigrationRunner) RecordActionResult(ctx context.Context, operatorID string, result *types.ActionResultV1) error {
	controller, ok := r.Controller.(actionAwareMigrationController)
	if !ok {
		return nil
	}
	return controller.RecordActionResult(ctx, operatorID, result)
}

// Observe는 기존 Migration 상태를 공통 종료 상태로 변환한다.
func (r ControllerMigrationRunner) Observe(_ context.Context, operatorID string) (MigrationObservation, error) {
	if r.Controller == nil {
		return MigrationObservation{}, fmt.Errorf("migration controller is not configured")
	}
	response, err := r.Controller.GetMigrationStatus(operatorID)
	if err != nil {
		return MigrationObservation{}, err
	}
	switch response.Status {
	case types.MigrationStatusCompleted:
		obs := MigrationObservation{Terminal: true, Succeeded: true, Evidence: response.Message}
		if response.Details != nil {
			obs.NewPodName = response.Details.NewPodName
			obs.TargetNode = response.Details.ReservedNode
			obs.WorkCaps = response.Details.WorkCaps
		}
		return obs, nil
	case types.MigrationStatusFailed, types.MigrationStatusRejected, types.MigrationStatusCancelled:
		obs := MigrationObservation{Terminal: true, Evidence: response.Message}
		if response.Details != nil {
			obs.WorkCaps = response.Details.WorkCaps
		}
		return obs, nil
	default:
		return MigrationObservation{Evidence: "migration is still pending or running"}, nil
	}
}
