package types

import "time"

// AutoscalingRequest represents a request to configure autoscaling for a workload
type AutoscalingRequest struct {
	// Target workload information
	WorkloadName      string `json:"workload_name" binding:"required"`
	WorkloadNamespace string `json:"workload_namespace" binding:"required"`
	WorkloadType      string `json:"workload_type,omitempty"` // auto, Deployment, StatefulSet, ReplicaSet

	// Scaling parameters
	MinReplicas  int32 `json:"min_replicas" binding:"required"`
	MaxReplicas  int32 `json:"max_replicas" binding:"required"`
	TargetCPU    int32 `json:"target_cpu_percent,omitempty"`    // Target CPU utilization percentage
	TargetMemory int32 `json:"target_memory_percent,omitempty"` // Target memory utilization percentage
	TargetGPU    int32 `json:"target_gpu_percent,omitempty"`    // Target GPU utilization percentage

	// Storage I/O parameters (AI/ML workload data-intensive scenarios)
	TargetStorageReadThroughput  int64 `json:"target_storage_read_throughput_mbps,omitempty"`  // Target read throughput in MB/s
	TargetStorageWriteThroughput int64 `json:"target_storage_write_throughput_mbps,omitempty"` // Target write throughput in MB/s
	TargetStorageIOPS            int64 `json:"target_storage_iops,omitempty"`                  // Target I/O operations per second

	// Advanced settings
	ScaleUpPolicy   *ScalingPolicy `json:"scale_up_policy,omitempty"`
	ScaleDownPolicy *ScalingPolicy `json:"scale_down_policy,omitempty"`
}

// ScalingPolicy defines the policy for scaling operations
type ScalingPolicy struct {
	StabilizationWindowSeconds int32  `json:"stabilization_window_seconds,omitempty"` // Time to wait before scaling
	SelectPolicy               string `json:"select_policy,omitempty"`                // Max, Min, Disabled
	MaxScaleChange             int32  `json:"max_scale_change,omitempty"`             // Maximum number of replicas to change at once
}

// AutoscalingResponse represents the response for an autoscaling request
type AutoscalingResponse struct {
	AutoscalingID string              `json:"autoscaling_id"`
	Status        AutoscalingStatus   `json:"status"`
	Message       string              `json:"message"`
	Details       *AutoscalingDetails `json:"details,omitempty"`
}

// AutoscalingStatus represents the current status of autoscaling
type AutoscalingStatus string

const (
	AutoscalingStatusActive   AutoscalingStatus = "active"
	AutoscalingStatusInactive AutoscalingStatus = "inactive"
	AutoscalingStatusFailed   AutoscalingStatus = "failed"
)

// AutoscalingDetails contains detailed information about the autoscaling configuration
type AutoscalingDetails struct {
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       *time.Time `json:"updated_at,omitempty"`
	CurrentReplicas int32      `json:"current_replicas"`
	DesiredReplicas int32      `json:"desired_replicas"`

	// Current metrics
	CurrentCPU    int32 `json:"current_cpu_percent,omitempty"`
	CurrentMemory int32 `json:"current_memory_percent,omitempty"`
	CurrentGPU    int32 `json:"current_gpu_percent,omitempty"`

	// Current storage I/O metrics
	CurrentStorageReadThroughput  int64 `json:"current_storage_read_throughput_mbps,omitempty"`
	CurrentStorageWriteThroughput int64 `json:"current_storage_write_throughput_mbps,omitempty"`
	CurrentStorageIOPS            int64 `json:"current_storage_iops,omitempty"`

	// Scaling events
	LastScaleTime  *time.Time `json:"last_scale_time,omitempty"`
	ScaleUpCount   int64      `json:"scale_up_count"`
	ScaleDownCount int64      `json:"scale_down_count"`

	// HPA name — 이 오케스트레이터는 HPA 객체를 만들지 않으므로(자체 루프로 replicas 조정) 비워 둔다.
	HPAName string `json:"hpa_name,omitempty"`

	// v2.13 item 7: 마지막 replicas 변경의 효과 판정. 변경이 없으면 effect_state=none_recorded 이고
	// effect 는 없다(판정하지 않음). 판정 대기 중이면 pending.
	EffectState string            `json:"effect_state"`
	Effect      *OperatorEffectV1 `json:"effect,omitempty"`

	// v2.13 bundle 1: 롤백(replicas_before 복원) 뒤 같은 방향 재조치 보류. 롤백이 없으면(스위치 꺼짐 포함) 없다.
	RollbackHold *ScalingRollbackHold `json:"rollback_hold,omitempty"`
}

// ScalingRollbackHold 는 롤백된 조치와 같은 방향(scale_up | scale_down)의 스케일을 Until 까지 보류한다는 기록이다.
type ScalingRollbackHold struct {
	Direction string    `json:"direction"`
	Until     time.Time `json:"until"`
	Reason    string    `json:"reason"`
}

// AutoscalingMetrics represents metrics for autoscaling operations
type AutoscalingMetrics struct {
	TotalAutoscalers      int64   `json:"total_autoscalers"`
	ActiveAutoscalers     int64   `json:"active_autoscalers"`
	TotalScaleUps         int64   `json:"total_scale_ups"`
	TotalScaleDowns       int64   `json:"total_scale_downs"`
	AverageCPUUtilization float64 `json:"average_cpu_utilization"`
}
