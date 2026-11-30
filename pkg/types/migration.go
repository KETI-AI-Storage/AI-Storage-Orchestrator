// Package types는 마이그레이션 요청과 응답 모델을 정의한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package types

import "time"

// PodRef represents a reference to a pod with namespace
type PodRef struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

// MigrationRequest represents a pod migration request
type MigrationRequest struct {
	// Source pod information
	PodName      string `json:"pod_name,omitempty"`
	PodNamespace string `json:"pod_namespace,omitempty"`
	SourceNode   string `json:"source_node,omitempty"`

	// Workload-based target information
	WorkloadName      string `json:"workload_name,omitempty"`
	WorkloadNamespace string `json:"workload_namespace,omitempty"`
	WorkloadType      string `json:"workload_type,omitempty"` // auto, Deployment, StatefulSet, Job, Workflow, Pod

	// Target node information
	TargetNode string `json:"target_node" binding:"required"`

	// Migration options
	PreservePV         bool                   `json:"preserve_pv,omitempty"`
	ForceRestart       bool                   `json:"force_restart,omitempty"`
	Timeout            int                    `json:"timeout,omitempty"` // seconds
	Stage              string                 `json:"stage,omitempty"`
	RunID              string                 `json:"run_id,omitempty"`
	PolicyName         string                 `json:"policy_name,omitempty"`
	Action             string                 `json:"action,omitempty"`
	ResourceRequests   map[string]string      `json:"resource_requests,omitempty"`
	SchedulerName      string                 `json:"scheduler_name,omitempty"`
	NodeSelector       map[string]string      `json:"node_selector,omitempty"`
	Affinity           map[string]interface{} `json:"affinity,omitempty"`
	QueueLabel         string                 `json:"queue_label,omitempty"`
	StorageAnnotations map[string]string      `json:"storage_annotations,omitempty"`
	PolicyAnnotations  map[string]string      `json:"policy_annotations,omitempty"`
	Context            *ContextEnvelopeV1     `json:"context,omitempty"`
}

// MigrationResponse represents the response for a migration request
type MigrationResponse struct {
	MigrationID     string            `json:"migration_id"`
	Status          MigrationStatus   `json:"status"`
	Message         string            `json:"message"`
	Details         *MigrationDetails `json:"details,omitempty"`
	ContextID       string            `json:"context_id,omitempty"`
	ContextRevision int64             `json:"context_revision,omitempty"`
}

// MigrationStatus represents the current status of a migration
type MigrationStatus string

const (
	MigrationStatusPending   MigrationStatus = "pending"
	MigrationStatusRunning   MigrationStatus = "running"
	MigrationStatusCompleted MigrationStatus = "completed"
	MigrationStatusFailed    MigrationStatus = "failed"
	MigrationStatusCancelled MigrationStatus = "cancelled"
	// MigrationStatusRejected marks a migration refused before execution because the target is
	// unsupported (e.g. a controller-managed pod). No side effects run for a rejected migration.
	MigrationStatusRejected MigrationStatus = "rejected"
)

// MigrationDetails contains detailed information about the migration process
type MigrationDetails struct {
	StartTime time.Time      `json:"start_time"`
	EndTime   *time.Time     `json:"end_time,omitempty"`
	Duration  *time.Duration `json:"duration,omitempty"`

	// Resource usage before migration
	OriginalResources *ResourceUsage `json:"original_resources,omitempty"`
	// Resource usage after migration
	OptimizedResources *ResourceUsage `json:"optimized_resources,omitempty"`

	// Container status information
	ContainerStates []ContainerState `json:"container_states,omitempty"`

	// PV checkpoint information
	CheckpointPath string `json:"checkpoint_path,omitempty"`
	PVClaimName    string `json:"pv_claim_name,omitempty"`

	// New pod information after migration
	NewPodName   string            `json:"new_pod_name,omitempty"`
	CurrentStage string            `json:"current_stage,omitempty"`
	StageHistory []StageTransition `json:"stage_history,omitempty"`
	ErrorMessage string            `json:"error_message,omitempty"`

	// v2.13 soft reservation (2PC): reservation id and the node it holds (may differ from the
	// requested target after the same-rack fallback).
	ReservationID string `json:"reservation_id,omitempty"`
	ReservedNode  string `json:"reserved_node,omitempty"`
	// v2.13 Kueue A: name of the Kueue Job that runs the moved training (empty for bare-pod moves).
	KueueJobName string `json:"kueue_job_name,omitempty"`
	// v2.13 bundle 3 item 5: 이동 작업 CPU·대역폭 상한 기록(MIGRATION_WORK_CAPS_ENABLED=true 일 때만).
	WorkCaps *WorkCapsRecord `json:"work_caps,omitempty"`
}

// WorkCapsRecord 는 이동 작업 보조 컨테이너에 건 상한과 그 적용 여부다(v2.13 bundle 3 item 5).
// AppliedTo 는 상한을 실제로 건 보조 파드(<ns>/<name>)이고, 비어 있으면 Notes 에 사유가 있다.
// BandwidthLayers: tool=applied(...)|unavailable(사유), cni_annotation=applied(...)|unavailable(사유).
type WorkCapsRecord struct {
	Enabled         bool              `json:"enabled"`
	CPULimit        string            `json:"cpu_limit,omitempty"`
	MemoryLimit     string            `json:"memory_limit,omitempty"`
	BandwidthMbps   int64             `json:"bandwidth_mbps,omitempty"`
	AppliedTo       []string          `json:"applied_to"`
	BandwidthLayers map[string]string `json:"bandwidth_layers,omitempty"`
	Notes           []string          `json:"notes,omitempty"`
}

// Clone 은 깊은 복사다.
func (r *WorkCapsRecord) Clone() *WorkCapsRecord {
	if r == nil {
		return nil
	}
	c := *r
	c.AppliedTo = append([]string{}, r.AppliedTo...)
	c.Notes = append([]string(nil), r.Notes...)
	if r.BandwidthLayers != nil {
		c.BandwidthLayers = make(map[string]string, len(r.BandwidthLayers))
		for k, v := range r.BandwidthLayers {
			c.BandwidthLayers[k] = v
		}
	}
	return &c
}

type StageTransition struct {
	Stage      string    `json:"stage"`
	Status     string    `json:"status"`
	Path       string    `json:"path"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Message    string    `json:"message,omitempty"`
}

// ResourceUsage represents CPU and memory usage
type ResourceUsage struct {
	CPUUsage    float64   `json:"cpu_usage"`    // CPU cores
	MemoryUsage int64     `json:"memory_usage"` // bytes
	Timestamp   time.Time `json:"timestamp"`
}

// ContainerState represents the state of a container during migration
type ContainerState struct {
	Name          string `json:"name"`
	State         string `json:"state"` // waiting, running, completed
	RestartCount  int32  `json:"restart_count"`
	ShouldMigrate bool   `json:"should_migrate"` // whether this container should be migrated
}

// MigrationMetrics represents performance metrics for migrations
type MigrationMetrics struct {
	TotalMigrations      int64         `json:"total_migrations"`
	SuccessfulMigrations int64         `json:"successful_migrations"`
	FailedMigrations     int64         `json:"failed_migrations"`
	AverageDuration      time.Duration `json:"average_duration"`
	CPUSavings           float64       `json:"cpu_savings_percentage"`
	MemorySavings        float64       `json:"memory_savings_percentage"`
}
