// Package controller는 실행 Context 저장 실패 시 동작 중단을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package controller

import (
	"context"
	"errors"
	"testing"

	"ai-storage-orchestrator/pkg/types"

	"github.com/stretchr/testify/mock"
)

type failingContextStore struct{}

func (failingContextStore) Put(context.Context, *types.ContextEnvelopeV1, int64) (*types.ContextEnvelopeV1, error) {
	return nil, errors.New("context store unavailable")
}

func (failingContextStore) Get(context.Context, string) (*types.ContextEnvelopeV1, error) {
	return nil, errors.New("context store unavailable")
}

func (failingContextStore) GetLatest(context.Context, string, string, string) (*types.ContextEnvelopeV1, error) {
	return nil, errors.New("context store unavailable")
}

// TestProvisioningStopsBeforePlanWhenContextSaveFails는 Context 저장 실패 시 실행 계획도 남기지 않는지 검증한다.
func TestProvisioningStopsBeforePlanWhenContextSaveFails(t *testing.T) {
	plans := NewStageExecutionPlanStore()
	controller := NewProvisioningController(new(MockK8sClient), nil, plans, nil, ContextPersistenceConfig{Enabled: true, Store: failingContextStore{}})
	_, err := controller.CreateProvisioning(&types.ProvisioningRequest{
		WorkloadName:      "training",
		WorkloadNamespace: "ml",
		WorkloadType:      "training",
		StorageSize:       "1Gi",
		RunID:             "run-1",
		TargetStage:       "storage",
	})
	if err == nil {
		t.Fatal("CreateProvisioning() error = nil, context 저장 실패 시 실행이 중단되어야 함")
	}
	if _, found := plans.Get("ml", "run-1", "storage"); found {
		t.Fatal("StageExecutionPlan이 저장됨, context 저장 실패 뒤에는 계획 저장이 없어야 함")
	}
}

// TestStageExecutionPlanStoreSeparatesNamespaces는 같은 run/stage가 서로 다른 namespace에서 충돌하지 않는지 검증한다.
func TestStageExecutionPlanStoreSeparatesNamespaces(t *testing.T) {
	store := NewStageExecutionPlanStore()
	store.Save(&types.StageExecutionPlan{Namespace: "team-a", RunID: "run-1", TargetStage: "train", Kind: "migration"})
	store.Save(&types.StageExecutionPlan{Namespace: "team-b", RunID: "run-1", TargetStage: "train", Kind: "provisioning"})

	plan, found := store.Get("team-a", "run-1", "train")
	if !found || plan.Kind != "migration" {
		t.Fatalf("team-a 계획 = %#v, found=%v", plan, found)
	}
	plan, found = store.Get("team-b", "run-1", "train")
	if !found || plan.Kind != "provisioning" {
		t.Fatalf("team-b 계획 = %#v, found=%v", plan, found)
	}
}

// TestProvisioningPersistsContextBeforePlan은 저장된 Context 식별자가 응답과 계획에 반영되는지 검증한다.
func TestProvisioningPersistsContextBeforePlan(t *testing.T) {
	plans := NewStageExecutionPlanStore()
	contexts, err := NewFileContextStore("")
	if err != nil {
		t.Fatalf("NewFileContextStore() error = %v", err)
	}
	k8sClient := new(MockK8sClient)
	k8sClient.On("CreatePVCWithAnnotations", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(errors.New("test stop"))
	controller := NewProvisioningController(k8sClient, nil, plans, nil, ContextPersistenceConfig{Enabled: true, Store: contexts})
	response, err := controller.CreateProvisioning(&types.ProvisioningRequest{
		WorkloadName:      "training",
		WorkloadNamespace: "ml",
		WorkloadType:      "training",
		StorageSize:       "1Gi",
		RunID:             "run-1",
		TargetStage:       "storage",
	})
	if err != nil {
		t.Fatalf("CreateProvisioning() error = %v", err)
	}
	if response.ContextID == "" || response.ContextRevision != 1 {
		t.Fatalf("Context 응답 = id:%q revision:%d", response.ContextID, response.ContextRevision)
	}
	plan, found := plans.Get("ml", "run-1", "storage")
	if !found || plan.ContextID != response.ContextID || plan.ContextRevision != response.ContextRevision {
		t.Fatalf("계획 Context = %#v, found=%v", plan, found)
	}
}

// TestExecutionContextEnvelopePreservesWorkload는 producer가 호출자 제공 Workload{}를 보존함을 검증한다(C-6/P2).
func TestExecutionContextEnvelopePreservesWorkload(t *testing.T) {
	input := &types.ContextEnvelopeV1{
		ContextID: "ctx-01",
		Workload:  &types.ContextWorkload{Kind: "Workflow", Name: "prep-4417", UID: "wf-1", PodName: "prep-4417-decode-2", PodUID: "pod-1"},
	}
	envelope := executionContextEnvelope(input, "keti-workload", "prep-4417", "decode")
	if envelope.Workload == nil {
		t.Fatal("workload dropped by producer")
	}
	if envelope.Workload.Name != "prep-4417" || envelope.Workload.PodUID != "pod-1" {
		t.Fatalf("workload fields lost: %#v", envelope.Workload)
	}
	if envelope.Scope.Namespace != "keti-workload" || envelope.Scope.RunID != "prep-4417" || envelope.Scope.StageID != "decode" {
		t.Fatalf("scope not set: %#v", envelope.Scope)
	}
}
