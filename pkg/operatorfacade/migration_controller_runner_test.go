// Package operatorfacade는 기존 MigrationController adapter를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-07
package operatorfacade

import (
	"ai-storage-orchestrator/pkg/types"
	"context"
	"errors"
	"testing"
	"time"
)

type migrationControllerStub struct {
	response *types.MigrationResponse
	startErr error
	received *types.MigrationRequest
	plan     *types.ActionPlanV1
	result   *types.ActionResultV1
}

func (s *migrationControllerStub) StartMigration(request *types.MigrationRequest) (*types.MigrationResponse, error) {
	s.received = request
	return s.response, s.startErr
}
func (s *migrationControllerStub) GetMigrationStatus(string) (*types.MigrationResponse, error) {
	return s.response, s.startErr
}
func (s *migrationControllerStub) StartMigrationForAction(request *types.MigrationRequest, plan *types.ActionPlanV1) (*types.MigrationResponse, error) {
	s.received = request
	s.plan = plan
	return s.response, s.startErr
}
func (s *migrationControllerStub) RecordActionResult(_ context.Context, _ string, result *types.ActionResultV1) error {
	s.result = result
	return nil
}

func TestControllerMigrationRunnerSuccessFailureAndRequestMapping(t *testing.T) {
	plan := testMigrationPlan()
	stub := &migrationControllerStub{response: &types.MigrationResponse{MigrationID: "migration-1", Status: types.MigrationStatusCompleted, Message: "done"}}
	runner := ControllerMigrationRunner{Controller: stub, Timeout: 5 * time.Second}
	id, err := runner.Execute(context.Background(), plan)
	if err != nil || id != "migration-1" || stub.received.SourceNode != "node-source" || stub.received.TargetNode != "node-target" || stub.received.Timeout != 5 || stub.plan.ActionID != plan.ActionID {
		t.Fatalf("unexpected execute: id=%s request=%#v err=%v", id, stub.received, err)
	}
	if err := runner.RecordActionResult(context.Background(), id, &types.ActionResultV1{ActionID: plan.ActionID}); err != nil || stub.result == nil || stub.result.ActionID != plan.ActionID {
		t.Fatalf("action result was not mirrored: result=%#v err=%v", stub.result, err)
	}
	result, err := runner.Observe(context.Background(), id)
	if err != nil || !result.Succeeded {
		t.Fatalf("unexpected success observation %#v err=%v", result, err)
	}
	stub.response.Status = types.MigrationStatusFailed
	result, err = runner.Observe(context.Background(), id)
	if err != nil || result.Succeeded {
		t.Fatalf("failed migration must not succeed %#v err=%v", result, err)
	}
	stub.startErr = errors.New("controller unavailable")
	if _, err := runner.Execute(context.Background(), plan); err == nil {
		t.Fatal("expected controller error")
	}
}
