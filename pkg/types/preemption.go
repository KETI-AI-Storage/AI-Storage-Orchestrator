package types

import "time"

// PreemptionRequest represents a request to preempt low-priority pods
type PreemptionRequest struct {
	// NodeName is the node to free up resources on
	NodeName string `json:"node_name" binding:"required"`

	// Namespace to target for preemption (empty means all namespaces)
	Namespace string `json:"namespace,omitempty"`

	// ResourceType to free up: "cpu", "memory", "gpu", "storage", "all"
	ResourceType string `json:"resource_type" binding:"required"`

	// TargetAmount is the amount of resource to free (e.g., "4000m" for CPU, "8Gi" for memory)
	TargetAmount string `json:"target_amount" binding:"required"`

	// Strategy for selecting pods to preempt
	// Options: "lowest_priority", "youngest", "largest_resource", "weighted_score"
	Strategy string `json:"strategy,omitempty"` // default: "lowest_priority"

	// MinPriority is the minimum priority class value to consider for preemption
	// Pods with priority < MinPriority can be preempted
	MinPriority int32 `json:"min_priority,omitempty"` // default: 0

	// MaxPodsToPreempt limits the number of pods to preempt
	MaxPodsToPreempt int32 `json:"max_pods_to_preempt,omitempty"` // default: 10

	// GracePeriodSeconds for pod termination
	GracePeriodSeconds int64 `json:"grace_period_seconds,omitempty"` // default: 30

	// ProtectedNamespaces are namespaces that should not be preempted
	ProtectedNamespaces []string `json:"protected_namespaces,omitempty"`

	// Reason for preemption (for auditing)
	Reason string `json:"reason,omitempty"`

	// v2.13 item 7: 이 선점으로 스케줄되어야 할 Pending 파드(수혜 파드). 지정하면 수혜 파드 priority 보다
	// 낮은 파드만 퇴거하고(MinPriority 는 수혜 파드 priority 이하로 제한), 효과는 수혜 파드가 실제로 스케줄됐는지로 판정한다.
	BeneficiaryPod       string `json:"beneficiary_pod,omitempty"`
	BeneficiaryNamespace string `json:"beneficiary_namespace,omitempty"`
}

// PreemptionResponse represents the response after initiating preemption
type PreemptionResponse struct {
	PreemptionID string             `json:"preemption_id"`
	Status       PreemptionStatus   `json:"status"`
	Message      string             `json:"message,omitempty"`
	Details      *PreemptionDetails `json:"details,omitempty"`
}

// PreemptionStatus represents the status of a preemption operation
type PreemptionStatus string

const (
	PreemptionStatusPending   PreemptionStatus = "pending"
	PreemptionStatusAnalyzing PreemptionStatus = "analyzing"
	PreemptionStatusExecuting PreemptionStatus = "executing"
	PreemptionStatusCompleted PreemptionStatus = "completed"
	PreemptionStatusFailed    PreemptionStatus = "failed"
)

// PreemptionDetails contains detailed information about a preemption operation
type PreemptionDetails struct {
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`

	// Node state before preemption
	InitialNodeState NodeResourceState `json:"initial_node_state"`

	// Target resource to free
	TargetResourceType   string `json:"target_resource_type"`
	TargetResourceAmount string `json:"target_resource_amount"`

	// Candidates for preemption
	PreemptionCandidates []PreemptionCandidate `json:"preemption_candidates,omitempty"`

	// Execution results
	PreemptedPods []PreemptedPodInfo `json:"preempted_pods,omitempty"`

	// Statistics
	TotalPodsAnalyzed     int32 `json:"total_pods_analyzed"`
	PodsToPreempt         int32 `json:"pods_to_preempt"`
	SuccessfulPreemptions int32 `json:"successful_preemptions"`
	FailedPreemptions     int32 `json:"failed_preemptions"`

	// 퇴거에 성공한 파드의 요청량 합(cpu·memory·gpu). 스케줄링 관점의 할당 해제이며 실측 사용량이 아니다.
	RequestsReleased ResourceAmount `json:"requests_released"`

	// v2.13 item 7: 실측 해제량 — 퇴거한 파드 중 대상 노드에서 더 이상 할당되지 않은 파드(라이브 파드 목록에서
	// 그 UID 가 사라졌거나 종료 phase)의 요청량 합. 읽지 못하면 availability=unavailable + 사유(값을 만들지 않는다).
	MeasuredFreed MeasuredFreedRequests `json:"measured_freed"`

	// Whether target was achieved (TargetBasis 기준)
	TargetAchieved bool `json:"target_achieved"`

	// TargetAchieved 판정 기준: "measured_freed_requests"(실측 해제량), "pending:<사유>" 또는 "unavailable:<사유>"
	TargetBasis string `json:"target_basis,omitempty"`

	// v2.13 item 7: 수혜 파드(ns/name)와 그 priority. 퇴거 후보는 이 priority 보다 낮은 파드뿐이다.
	Beneficiary         string `json:"beneficiary,omitempty"`
	BeneficiaryPriority *int32 `json:"beneficiary_priority,omitempty"`
	// EffectState 는 none_recorded(퇴거 없음) | pending(판정 구간 대기) | judged 이다.
	EffectState string            `json:"effect_state"`
	Effect      *OperatorEffectV1 `json:"effect,omitempty"`

	// v2.13 bundle 1: 회수 전 체크포인트 저장 시간(PREEMPTION_CHECKPOINT_GRACE_ENABLED 일 때만). 퇴거는 SIGTERM 뒤
	// 이 시간만큼 기다린다 — SIGTERM 에 체크포인트를 저장하는지는 워크로드에 달렸다(Note 에 밝힌다).
	CheckpointGraceSeconds *int64 `json:"checkpoint_grace_seconds,omitempty"`
	CheckpointGraceNote    string `json:"checkpoint_grace_note,omitempty"`

	// Error message if failed
	ErrorMessage string `json:"error_message,omitempty"`
}

// NodeResourceState represents the resource state of a node
type NodeResourceState struct {
	NodeName          string `json:"node_name"`
	CPUAllocatable    string `json:"cpu_allocatable"`
	MemoryAllocatable string `json:"memory_allocatable"`
	GPUAllocatable    int32  `json:"gpu_allocatable"`
	CPURequested      string `json:"cpu_requested"`
	MemoryRequested   string `json:"memory_requested"`
	GPURequested      int32  `json:"gpu_requested"`
	CPUPercent        int32  `json:"cpu_percent"`
	MemoryPercent     int32  `json:"memory_percent"`
	GPUPercent        int32  `json:"gpu_percent"`
	PodCount          int32  `json:"pod_count"`
}

// PreemptionCandidate represents a pod candidate for preemption
type PreemptionCandidate struct {
	PodName          string         `json:"pod_name"`
	PodNamespace     string         `json:"pod_namespace"`
	PriorityClass    string         `json:"priority_class,omitempty"`
	PriorityValue    int32          `json:"priority_value"`
	ResourceRequests ResourceAmount `json:"resource_requests"`
	CreationTime     time.Time      `json:"creation_time"`
	Age              string         `json:"age"`              // human readable age
	PreemptionScore  float64        `json:"preemption_score"` // Lower score = preempt first
	PreemptionReason string         `json:"preemption_reason"`
	Selected         bool           `json:"selected"` // Whether this pod is selected for preemption
	UID              string         `json:"uid,omitempty"`
	OwnerKind        string         `json:"owner_kind,omitempty"`
	OwnerUID         string         `json:"owner_uid,omitempty"`
	OwnerName        string         `json:"owner_name,omitempty"`
}

// PreemptedPodInfo contains information about a preempted pod
type PreemptedPodInfo struct {
	PodName       string    `json:"pod_name"`
	PodNamespace  string    `json:"pod_namespace"`
	PriorityValue int32     `json:"priority_value"`
	PreemptedAt   time.Time `json:"preempted_at"`
	Status        string    `json:"status"` // success, failed
	ErrorMessage  string    `json:"error_message,omitempty"`
	// 이 파드의 요청량(cpu·memory·gpu). 실측 해제량이 아니다.
	RequestsReleased ResourceAmount `json:"requests_released"`
	// v2.13 item 7: 효과 판정용 식별자 — 파드 UID 와 controller owner(재생성 여부 확인).
	UID       string `json:"uid,omitempty"`
	OwnerKind string `json:"owner_kind,omitempty"`
	OwnerUID  string `json:"owner_uid,omitempty"`
	OwnerName string `json:"owner_name,omitempty"`
	// v2.13 bundle 1: 재개 경로 — controller(<kind>/<name>)(controller 가 다시 만든다; 저장 지점 재개는 워크로드가
	// 지원할 때만) 또는 not_possible(bare pod)(플랫폼이 다시 만들지 않는다).
	Resume string `json:"resume,omitempty"`
}

// MeasuredFreedRequests 는 퇴거 뒤 대상 노드에서 실제로 할당이 풀린 요청량(라이브 파드 목록 기준)이다.
type MeasuredFreedRequests struct {
	Availability string     `json:"availability"` // available | unavailable
	Reason       string     `json:"reason,omitempty"`
	CPU          string     `json:"cpu,omitempty"`
	Memory       string     `json:"memory,omitempty"`
	GPU          int32      `json:"gpu,omitempty"`
	CPUMilli     int64      `json:"cpu_milli,omitempty"`
	MemoryBytes  int64      `json:"memory_bytes,omitempty"`
	MeasuredAt   *time.Time `json:"measured_at,omitempty"`
	// Gone 은 대상 노드에서 할당이 풀린 퇴거 파드(ns/name), StillAllocated 는 아직 노드에 남아 있는 파드다.
	Gone           []string `json:"gone,omitempty"`
	StillAllocated []string `json:"still_allocated,omitempty"`
}

// MeasuredAvailability 는 측정하지 않은(또는 못한) 값을 지어내지 않고 사유와 함께 밝힌다.
type MeasuredAvailability struct {
	Availability string `json:"availability"` // available | unavailable
	Reason       string `json:"reason,omitempty"`
}

// ResourceAmount represents resource quantities
type ResourceAmount struct {
	CPU     string `json:"cpu,omitempty"`    // e.g., "2000m"
	Memory  string `json:"memory,omitempty"` // e.g., "4Gi"
	GPU     int32  `json:"gpu,omitempty"`
	Storage string `json:"storage,omitempty"` // e.g., "10Gi"

	// Storage I/O metrics for AI/ML workloads
	StorageReadMBps  int64 `json:"storage_read_mbps,omitempty"`  // Read throughput in MB/s
	StorageWriteMBps int64 `json:"storage_write_mbps,omitempty"` // Write throughput in MB/s
	StorageIOPS      int64 `json:"storage_iops,omitempty"`       // I/O operations per second
}

// PreemptionMetrics contains overall preemption metrics
type PreemptionMetrics struct {
	TotalPreemptionJobs   int32      `json:"total_preemption_jobs"`
	ActivePreemptionJobs  int32      `json:"active_preemption_jobs"`
	TotalPodsPreempted    int32      `json:"total_pods_preempted"`
	SuccessfulPreemptions int32      `json:"successful_preemptions"`
	FailedPreemptions     int32      `json:"failed_preemptions"`
	TotalCPUFreed         string     `json:"total_cpu_requests_released"`
	TotalMemoryFreed      string     `json:"total_memory_requests_released"`
	TotalGPUFreed         int32      `json:"total_gpu_requests_released"`
	LastPreemptionTime    *time.Time `json:"last_preemption_time,omitempty"`
}

// PreemptionStrategy defines how to select pods for preemption
type PreemptionStrategy string

const (
	// StrategyLowestPriority preempts lowest priority pods first
	StrategyLowestPriority PreemptionStrategy = "lowest_priority"

	// StrategyYoungest preempts youngest pods first (minimize work loss)
	StrategyYoungest PreemptionStrategy = "youngest"

	// StrategyLargestResource preempts pods with largest resource requests first
	StrategyLargestResource PreemptionStrategy = "largest_resource"

	// StrategyWeightedScore uses weighted scoring combining priority, age, and resource
	StrategyWeightedScore PreemptionStrategy = "weighted_score"

	// StrategyStorageIOHeaviest preempts pods with highest storage I/O first
	// Useful for freeing up storage bandwidth for high-priority AI/ML workloads
	StrategyStorageIOHeaviest PreemptionStrategy = "storage_io_heaviest"

	// StrategyStorageAwareWeighted uses weighted scoring including storage I/O metrics
	// Combines priority (30%), age (20%), compute resources (25%), storage I/O (25%)
	StrategyStorageAwareWeighted PreemptionStrategy = "storage_aware_weighted"
)

// PodResourceInfo contains pod resource information for preemption decisions
type PodResourceInfo struct {
	PodName       string
	PodNamespace  string
	PriorityClass string
	PriorityValue int32
	CPURequest    int64 // millicores
	MemoryRequest int64 // bytes
	GPURequest    int32
	CreationTime  time.Time
	// v2.13 item 7: 파드 UID 와 controller owner(효과 판정에서 재생성 확인용)
	UID       string
	OwnerKind string
	OwnerUID  string
	OwnerName string

	// Storage I/O metrics for AI/ML data-intensive workloads
	StorageReadMBps  int64 // Current read throughput in MB/s
	StorageWriteMBps int64 // Current write throughput in MB/s
	StorageIOPS      int64 // Current I/O operations per second
	PVCCount         int32 // Number of PVCs attached
	TotalPVCSize     int64 // Total PVC size in bytes
}
