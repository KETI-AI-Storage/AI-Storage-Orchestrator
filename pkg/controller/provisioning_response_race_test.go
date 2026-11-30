// Package controller는 CreateProvisioning 응답이 비동기 실행과 상태를 공유하지 않는지 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-10-06
package controller

import (
	"errors"
	"testing"

	"ai-storage-orchestrator/pkg/types"

	"github.com/stretchr/testify/mock"
)

// TestCreateProvisioningResponseIsSnapshot은 CreateProvisioning 응답의 Details가 실행 goroutine이
// 갱신하는 job.Details와 같은 포인터를 공유하지 않음을 검증한다(공유하면 응답 직렬화와 상태 갱신이 경합한다).
func TestCreateProvisioningResponseIsSnapshot(t *testing.T) {
	k8sClient := new(MockK8sClient)
	k8sClient.On("CreatePVCWithAnnotations", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(errors.New("test stop"))
	controller := NewProvisioningController(k8sClient, nil, NewStageExecutionPlanStore(), nil)

	response, err := controller.CreateProvisioning(&types.ProvisioningRequest{
		WorkloadName:      "training",
		WorkloadNamespace: "ml",
		WorkloadType:      "training",
		StorageSize:       "1Gi",
	})
	if err != nil {
		t.Fatalf("CreateProvisioning() error = %v", err)
	}
	if response.Status != types.ProvisioningStatusPending {
		t.Fatalf("response.Status = %q, want %q", response.Status, types.ProvisioningStatusPending)
	}

	controller.provisioningsMux.RLock()
	job := controller.provisionings[response.ProvisioningID]
	controller.provisioningsMux.RUnlock()
	if job == nil {
		t.Fatalf("job %s not stored", response.ProvisioningID)
	}
	if response.Details == job.Details {
		t.Fatal("response.Details aliases job.Details; 응답은 실행 goroutine과 공유되지 않는 스냅샷이어야 함")
	}
	if response.Details.PVCName != "pvc-training-provisio" || response.Details.ActualSize != "1Gi" {
		t.Fatalf("response.Details = %#v", response.Details)
	}
}
