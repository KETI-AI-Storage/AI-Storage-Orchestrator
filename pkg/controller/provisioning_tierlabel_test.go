package controller

import (
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

// v2.12: 티어 라벨 키는 웹훅·스케줄러와 같은 ai-storage-selected-tier(라벨), ai-storage/selected-tier(애노테이션)이다.
func TestProvisioningPVCMetadataUsesPlatformTierKeys(t *testing.T) {
	job := &ProvisioningJob{ID: "prov-1", Request: &types.ProvisioningRequest{WorkloadName: "w", WorkloadType: "training"}}
	labels, annotations := provisioningPVCMetadata(job, "NVME", "storage-nvme")
	if labels["ai-storage-selected-tier"] != "NVME" {
		t.Fatalf("label ai-storage-selected-tier = %q", labels["ai-storage-selected-tier"])
	}
	if _, wrong := labels["ai-storage/selected-tier"]; wrong {
		t.Fatalf("label must not use the annotation key ai-storage/selected-tier: %#v", labels)
	}
	if annotations["ai-storage/selected-tier"] != "NVME" {
		t.Fatalf("annotation ai-storage/selected-tier = %q", annotations["ai-storage/selected-tier"])
	}
	l2, a2 := provisioningPVCMetadata(job, "", "storage-nvme")
	if _, ok := l2["ai-storage-selected-tier"]; ok {
		t.Fatalf("unknown tier must not be labelled")
	}
	if _, ok := a2["ai-storage/selected-tier"]; ok {
		t.Fatalf("unknown tier must not be annotated")
	}
}
