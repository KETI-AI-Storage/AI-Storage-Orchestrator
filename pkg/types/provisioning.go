// Package types는 프로비저닝 요청과 응답 모델을 정의한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package types

import "time"

// ProvisioningRequest represents a request to provision storage for AI/ML workload
type ProvisioningRequest struct {
	// Target workload information
	WorkloadName      string `json:"workload_name" binding:"required"`
	WorkloadNamespace string `json:"workload_namespace" binding:"required"`
	WorkloadType      string `json:"workload_type" binding:"required"` // training, inference, data-pipeline
	RunID             string `json:"run_id,omitempty"`
	TargetStage       string `json:"target_stage,omitempty"`

	// Storage requirements
	StorageSize  string `json:"storage_size,omitempty"`  // e.g., "500Gi", "1Ti"
	StorageClass string `json:"storage_class,omitempty"` // tier: NVME, HDD (legacy L1~S3·storage-l*·burst/cache/performance/capacity/archive 호환)
	AccessMode   string `json:"access_mode,omitempty"`   // ReadWriteOnce, ReadWriteMany, ReadOnlyMany
	// AutoSize 는 v2.13 item 7 부터 크기를 만들지 않는다: 근거 없는 워크로드 유형별 크기(500/100/250/200Gi)를 지웠다.
	// auto_size=true 라도 storage_size 가 없으면 요청은 사유와 함께 거부된다(호환용 필드).
	AutoSize bool `json:"auto_size,omitempty"`

	// v2.13 item 7: PVCName 은 만들 PVC 이름이다(비우면 pvc-<workload>-<id>). 측정 트리거는 워크로드 파드가 참조하지만
	// 없는 claim 이름을 그대로 보내, 만든 PVC 가 그 파드를 풀어 주게 한다. BlockedPod 는 그 claim 때문에 Pending 인
	// 파드(WorkloadNamespace 안)이며, 지정하면 효과를 그 파드가 스케줄됐는지로 판정한다(PVCName 필수).
	PVCName    string `json:"pvc_name,omitempty"`
	BlockedPod string `json:"blocked_pod,omitempty"`

	// Performance requirements
	RequiredReadThroughput  int64 `json:"required_read_throughput_mbps,omitempty"`  // Required read throughput in MB/s
	RequiredWriteThroughput int64 `json:"required_write_throughput_mbps,omitempty"` // Required write throughput in MB/s
	RequiredIOPS            int64 `json:"required_iops,omitempty"`                  // Required IOPS

	// Advanced settings
	MountPath   string             `json:"mount_path,omitempty"`  // Mount path in container
	VolumeMode  string             `json:"volume_mode,omitempty"` // Filesystem or Block
	Labels      map[string]string  `json:"labels,omitempty"`      // Additional labels
	Annotations map[string]string  `json:"annotations,omitempty"` // Additional annotations
	Context     *ContextEnvelopeV1 `json:"context,omitempty"`
}

// ProvisioningResponse represents the response for a provisioning request
type ProvisioningResponse struct {
	ProvisioningID  string               `json:"provisioning_id"`
	Status          ProvisioningStatus   `json:"status"`
	Message         string               `json:"message"`
	Details         *ProvisioningDetails `json:"details,omitempty"`
	ContextID       string               `json:"context_id,omitempty"`
	ContextRevision int64                `json:"context_revision,omitempty"`
}

// ProvisioningStatus represents the current status of provisioning
type ProvisioningStatus string

const (
	ProvisioningStatusPending  ProvisioningStatus = "pending"
	ProvisioningStatusCreating ProvisioningStatus = "creating"
	ProvisioningStatusReady    ProvisioningStatus = "ready"
	ProvisioningStatusFailed   ProvisioningStatus = "failed"
	ProvisioningStatusDeleting ProvisioningStatus = "deleting"
)

// ProvisioningDetails contains detailed information about the provisioning
type ProvisioningDetails struct {
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
	ReadyAt   *time.Time `json:"ready_at,omitempty"`

	// Created resources
	PVCName     string `json:"pvc_name"`
	PVName      string `json:"pv_name,omitempty"`
	ActualSize  string `json:"actual_size"`
	ActualClass string `json:"actual_class"`

	// v2.13 item 7: 정적 프로파일에서 옮겨 적던 estimated_read/write_throughput·estimated_iops 는 측정값이 아니라 지웠다.

	// Workload binding
	BoundToWorkload bool     `json:"bound_to_workload"`
	MountedPods     []string `json:"mounted_pods,omitempty"`

	// FailureReason 은 실패 사유다(PVC 생성 실패·Bound 대기 실패).
	FailureReason string `json:"failure_reason,omitempty"`

	// v2.13 item 7: 효과 판정. BlockedPod = 이 claim 때문에 Pending 이던 파드(ns/name, 요청에 있을 때만).
	// EffectState = none_recorded(막힌 파드 없음·PVC 미 Bound) | pending(Bound 뒤 파드 스케줄 대기) | judged.
	BlockedPod  string            `json:"blocked_pod,omitempty"`
	EffectState string            `json:"effect_state,omitempty"`
	Effect      *OperatorEffectV1 `json:"effect,omitempty"`
}

// ProvisioningMetrics represents metrics for provisioning operations
type ProvisioningMetrics struct {
	TotalProvisionings      int64   `json:"total_provisionings"`
	ActiveProvisionings     int64   `json:"active_provisionings"`
	TotalStorageProvisioned string  `json:"total_storage_provisioned"` // e.g., "5Ti"
	AverageProvisionTime    float64 `json:"average_provision_time_seconds"`
}

// StorageProfile 은 tier 설명이다. v2.13 item 7: 4티어 시절 추정치(read/write MB/s·IOPS)는 측정값이 아니라 지웠다.
type StorageProfile struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// WorkloadStorageRecommendation provides storage recommendations based on workload type
type WorkloadStorageRecommendation struct {
	WorkloadType       string         `json:"workload_type"`
	RecommendedSize    string         `json:"recommended_size"` // v2.13 item 7: 근거 없는 크기는 추천하지 않는다(항상 "")
	RecommendedClass   string         `json:"recommended_class"`
	RecommendedProfile StorageProfile `json:"recommended_profile"`
	Reasoning          string         `json:"reasoning"`
}
