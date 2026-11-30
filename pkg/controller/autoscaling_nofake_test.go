package controller

import (
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

// HPA 객체를 만들지 않으므로 HPA 이름을 지어내지 않는다.
func TestCreateAutoscalerDoesNotInventHPAName(t *testing.T) {
	ac := NewAutoscalingController(new(MockK8sClient))
	resp, err := ac.CreateAutoscaler(&types.AutoscalingRequest{
		WorkloadName: "w", WorkloadNamespace: "ns", WorkloadType: "deployment",
		MinReplicas: 1, MaxReplicas: 3, TargetCPU: 70,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ac.DeleteAutoscaler(resp.AutoscalingID)
	if resp.Details.HPAName != "" {
		t.Fatalf("invented HPA name %q", resp.Details.HPAName)
	}
}
