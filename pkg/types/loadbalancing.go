package types

import "time"

// LoadbalancingRequest represents a request to rebalance pods across nodes
type LoadbalancingRequest struct {
	// Namespace to target for loadbalancing (empty means all namespaces)
	Namespace string `json:"namespace,omitempty"`

	// TargetNodes is a list of node names to consider for loadbalancing
	// If empty, all nodes will be considered
	TargetNodes []string `json:"target_nodes,omitempty"`

	// Strategy defines the loadbalancing strategy
	// Options: "least_loaded", "load_spreading", "storage_aware"
	Strategy string `json:"strategy"`

	// Thresholds for triggering loadbalancing
	CPUThreshold    int32 `json:"cpu_threshold,omitempty"`    // Percentage (default: 80)
	MemoryThreshold int32 `json:"memory_threshold,omitempty"` // Percentage (default: 80)
	GPUThreshold    int32 `json:"gpu_threshold,omitempty"`    // Percentage (default: 80)

	// Storage I/O thresholds for AI/ML workloads
	StorageReadThreshold  int64 `json:"storage_read_threshold,omitempty"`  // MB/s threshold (default: 500)
	StorageWriteThreshold int64 `json:"storage_write_threshold,omitempty"` // MB/s threshold (default: 200)
	StorageIOPSThreshold  int64 `json:"storage_iops_threshold,omitempty"`  // IOPS threshold (default: 5000)

	// MaxMigrationsPerCycle limits how many pods can be migrated in one cycle
	MaxMigrationsPerCycle int32 `json:"max_migrations_per_cycle,omitempty"` // default: 5

	// Interval for periodic loadbalancing (in seconds, 0 means one-time)
	Interval int32 `json:"interval,omitempty"`

	// PreservePV indicates whether to preserve PersistentVolumes during migration
	PreservePV bool `json:"preserve_pv,omitempty"`

	// v2.13 item 7: UnderloadThreshold 는 legacy load_spreading 에서 "여유 노드" 로 보는 평균 사용률(%) 상한이다.
	// 0 이면 설정 기본값(LOADBALANCE_UNDERLOAD_THRESHOLD, 기본 50) — 측정값이 아니라 설정이며 status.config_defaults 에 남는다.
	UnderloadThreshold int32 `json:"underload_threshold,omitempty"`

	// v2.13 item 7: ImbalanceMinPoints > 0 이면 load_spreading 은 측정 편차 모드다 — 후보 노드(TargetNodes) 중
	// 측정 CPU 사용률 최고 노드와 최저 노드의 차이(%p)가 이 값 이상일 때만, 최고 노드의 실측 CPU 최다 파드 하나를
	// 최저 노드로 옮긴다(주기당 1건 — 효과 판정 구간에 이동 한 건만 들어가게). 정책 엔진의 측정 트리거가 채운다.
	ImbalanceMinPoints float64 `json:"imbalance_min_points,omitempty"`
	// TriggerResource 는 트리거 자원(CPU 등)이다. 이동 ActionPlan 의 trigger_resource 로 전달된다.
	TriggerResource string `json:"trigger_resource,omitempty"`
}

// LoadbalancingResponse represents the response after initiating loadbalancing
type LoadbalancingResponse struct {
	LoadbalancingID string                `json:"loadbalancing_id"`
	Status          LoadbalancingStatus   `json:"status"`
	Message         string                `json:"message,omitempty"`
	Details         *LoadbalancingDetails `json:"details,omitempty"`
}

// LoadbalancingStatus represents the status of a loadbalancing job
type LoadbalancingStatus string

const (
	LoadbalancingStatusPending   LoadbalancingStatus = "pending"
	LoadbalancingStatusAnalyzing LoadbalancingStatus = "analyzing"
	LoadbalancingStatusExecuting LoadbalancingStatus = "executing"
	LoadbalancingStatusCompleted LoadbalancingStatus = "completed"
	LoadbalancingStatusFailed    LoadbalancingStatus = "failed"
	LoadbalancingStatusCancelled LoadbalancingStatus = "cancelled"
)

// LoadbalancingDetails contains detailed information about a loadbalancing job
type LoadbalancingDetails struct {
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`

	// Cluster state before loadbalancing
	InitialState ClusterState `json:"initial_state"`

	// Planned migrations
	PlannedMigrations []MigrationPlan `json:"planned_migrations,omitempty"`

	// Execution results
	ExecutedMigrations []MigrationResult `json:"executed_migrations,omitempty"`

	// v2.13 bundle 1: 효과 DEGRADED 뒤 롤백 이동(옮긴 파드를 출발 노드로, migration closed loop 경유) 결과.
	RollbackMigrations []MigrationResult `json:"rollback_migrations,omitempty"`

	// Statistics
	TotalPodsAnalyzed    int32 `json:"total_pods_analyzed"`
	PodsToMigrate        int32 `json:"pods_to_migrate"`
	SuccessfulMigrations int32 `json:"successful_migrations"`
	FailedMigrations     int32 `json:"failed_migrations"`

	// SkippedMigrations 는 closed loop 가 실행하지 않은 이동 수다(cooldown·안티 진동·실행 꺼짐·대상 부적합).
	SkippedMigrations int32 `json:"skipped_migrations"`

	// Resource metrics improvement — v2.13 item 7: 더 이상 채우지 않는다(이동 직후 재측정은 효과가 아니었다).
	// 효과는 Effect(전체 after 구간 실측)로 본다.
	ResourceImprovement *ResourceImprovement `json:"resource_improvement,omitempty"`

	// v2.13 item 7: 효과 판정. 이동이 끝난 것이 없으면 none_recorded(판정 안 함), 판정 대기 중이면 pending.
	EffectState string            `json:"effect_state"`
	Effect      *OperatorEffectV1 `json:"effect,omitempty"`
	// ConfigDefaults 는 요청에 없어 설정 기본값을 쓴 임계값(key -> "값 (출처)")이다. 측정값이 아니다.
	ConfigDefaults map[string]string `json:"config_defaults,omitempty"`
	// PlanReason 은 이동 계획이 없을 때(또는 측정 편차 모드에서) 그 근거다.
	PlanReason string `json:"plan_reason,omitempty"`

	// Error message if failed
	ErrorMessage string `json:"error_message,omitempty"`
}

// ClusterState represents the resource utilization state of the cluster
type ClusterState struct {
	Timestamp    time.Time   `json:"timestamp"`
	Nodes        []NodeState `json:"nodes"`
	TotalPods    int32       `json:"total_pods"`
	BalanceScore float64     `json:"balance_score"` // 0-100, higher is more balanced
	// v2.13 item 7: BalanceScoreBasis 는 점수에 들어간 자원과 빠진 자원(미측정 노드)이다. 미측정 값은 0 으로 넣지 않는다.
	BalanceScoreBasis string `json:"balance_score_basis,omitempty"`
	// ExcludedNodes 는 상태를 읽지 못해 분석에서 빠진 노드와 사유다.
	ExcludedNodes map[string]string `json:"excluded_nodes,omitempty"`
}

// NodeState represents the resource state of a single node
type NodeState struct {
	NodeName       string `json:"node_name"`
	CPUPercent     int32  `json:"cpu_percent"`
	MemoryPercent  int32  `json:"memory_percent"`
	GPUPercent     int32  `json:"gpu_percent"`
	PodCount       int32  `json:"pod_count"`
	CPUCapacity    string `json:"cpu_capacity"`
	MemoryCapacity string `json:"memory_capacity"`
	GPUCapacity    int32  `json:"gpu_capacity"`
	Layer          string `json:"layer,omitempty"` // orchestration, compute, storage

	// Storage I/O metrics for AI/ML workloads
	StorageReadMBps    int64 `json:"storage_read_mbps"`   // Current read throughput in MB/s
	StorageWriteMBps   int64 `json:"storage_write_mbps"`  // Current write throughput in MB/s
	StorageIOPS        int64 `json:"storage_iops"`        // Current I/O operations per second
	StorageUtilization int32 `json:"storage_utilization"` // Storage utilization percentage (0-100)

	// v2.13 item 7: GPU·스토리지 값이 실측인지. false 면 위 값(0)은 측정값이 아니며 편차·점수에서 빠진다.
	GPUMeasured     bool `json:"gpu_measured"`
	StorageMeasured bool `json:"storage_measured"`
}

// MigrationPlan represents a planned pod migration
type MigrationPlan struct {
	PodName              string  `json:"pod_name"`
	PodNamespace         string  `json:"pod_namespace"`
	SourceNode           string  `json:"source_node"`
	TargetNode           string  `json:"target_node"`
	Reason               string  `json:"reason"`
	Priority             int32   `json:"priority"`              // Higher priority migrations executed first
	EstimatedImprovement float64 `json:"estimated_improvement"` // Expected balance score improvement
}

// MigrationResult represents the result of an executed migration
type MigrationResult struct {
	MigrationID  string `json:"migration_id"`
	PodName      string `json:"pod_name"`
	PodNamespace string `json:"pod_namespace"`
	SourceNode   string `json:"source_node"`
	TargetNode   string `json:"target_node"`
	// Status: success(closed loop 이동 완료), failed(실패·시간 초과), skipped(cooldown·안티 진동·실행 꺼짐·부적합)
	Status string `json:"status"`
	// v2.13 item 7: closed loop ActionPlan id 와 그 최종 상태.
	ActionID     string    `json:"action_id,omitempty"`
	ActionStatus string    `json:"action_status,omitempty"`
	StartTime    time.Time `json:"start_time"`
	EndTime      time.Time `json:"end_time"`
	Duration     float64   `json:"duration_seconds"`
	ErrorMessage string    `json:"error_message,omitempty"`
}

// ResourceImprovement tracks the improvement in resource utilization
type ResourceImprovement struct {
	CPUVarianceBefore       float64 `json:"cpu_variance_before"`
	CPUVarianceAfter        float64 `json:"cpu_variance_after"`
	MemoryVarianceBefore    float64 `json:"memory_variance_before"`
	MemoryVarianceAfter     float64 `json:"memory_variance_after"`
	GPUVarianceBefore       float64 `json:"gpu_variance_before"`
	GPUVarianceAfter        float64 `json:"gpu_variance_after"`
	BalanceScoreImprovement float64 `json:"balance_score_improvement"` // Percentage improvement

	// Storage I/O variance improvements
	StorageReadVarianceBefore  float64 `json:"storage_read_variance_before"`
	StorageReadVarianceAfter   float64 `json:"storage_read_variance_after"`
	StorageWriteVarianceBefore float64 `json:"storage_write_variance_before"`
	StorageWriteVarianceAfter  float64 `json:"storage_write_variance_after"`
	StorageIOPSVarianceBefore  float64 `json:"storage_iops_variance_before"`
	StorageIOPSVarianceAfter   float64 `json:"storage_iops_variance_after"`
}

// LoadbalancingMetrics contains overall loadbalancing metrics
type LoadbalancingMetrics struct {
	TotalLoadbalancingJobs  int32      `json:"total_loadbalancing_jobs"`
	ActiveLoadbalancingJobs int32      `json:"active_loadbalancing_jobs"`
	TotalMigrationsExecuted int32      `json:"total_migrations_executed"`
	SuccessfulMigrations    int32      `json:"successful_migrations"`
	FailedMigrations        int32      `json:"failed_migrations"`
	SkippedMigrations       int32      `json:"skipped_migrations"`
	AverageBalanceScore     float64    `json:"average_balance_score"`
	LastLoadbalancingTime   *time.Time `json:"last_loadbalancing_time,omitempty"`
}

// LoadbalancingStrategy defines the strategy for loadbalancing
type LoadbalancingStrategy string

const (
	// StrategyLeastLoaded moves pods to least loaded nodes
	StrategyLeastLoaded LoadbalancingStrategy = "least_loaded"

	// StrategyLoadSpreading spreads pods evenly across all nodes
	StrategyLoadSpreading LoadbalancingStrategy = "load_spreading"

	// StrategyStorageAware prioritizes storage layer nodes
	StrategyStorageAware LoadbalancingStrategy = "storage_aware"

	// StrategyWeighted considers weighted combination of all resources
	StrategyWeighted LoadbalancingStrategy = "weighted"

	// LBStrategyStorageIOBalanced balances nodes based on Storage I/O metrics
	// Useful for AI/ML workloads with heavy data loading requirements
	LBStrategyStorageIOBalanced LoadbalancingStrategy = "storage_io_balanced"

	// LBStrategyStorageAwareWeighted combines compute and storage I/O metrics
	// Uses weighted scoring: CPU (25%), Memory (25%), GPU (20%), Storage I/O (30%)
	LBStrategyStorageAwareWeighted LoadbalancingStrategy = "storage_aware_weighted"

	// StrategyPodCount 은 노드별 Pod 개수 편차만으로 imbalance 를 판정한다.
	// WHY: 데모 환경처럼 노드 CPU/Memory 사용률이 모두 낮은 경우 기존 strategy 들은 모두
	//      "Cluster is already balanced" 로 결정해 migration plan 을 만들지 않는다.
	//      Pod 분포 편차만으로 migration plan 을 만들어 demo 에서 실제 Pod 이동을 보장한다.
	StrategyPodCount LoadbalancingStrategy = "pod_count"
)
