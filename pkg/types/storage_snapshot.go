// Package types는 StorageSnapshot 공통 계약 모델을 정의한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package types

import "time"

const StorageSnapshotAPIVersionV1 = "metric.apollo.keti/v1"

// StorageSnapshotV1은 Pod, Node, PVC와 Context에 연결된 실제 수집 I/O 상태다.
// v2.9 확장 필드(Connection/CollectionStatus/Volumes/NodeMetrics)는 모두 선택 필드다(v1 하위 호환).
type StorageSnapshotV1 struct {
	APIVersion  string                 `json:"api_version"`
	SnapshotID  string                 `json:"snapshot_id"`
	Revision    int64                  `json:"revision"`
	Pod         string                 `json:"pod"`
	Node        string                 `json:"node"`
	PVC         string                 `json:"pvc"`
	TraceID     string                 `json:"trace_id"`
	ContextID   string                 `json:"context_id"`
	CollectedAt time.Time              `json:"collected_at"`
	Metrics     StorageSnapshotMetrics `json:"metrics"`

	// CollectionStatus는 규격 collection_status(ok/partial/stale)다.
	CollectionStatus string `json:"collection_status,omitempty"`
	// WindowSeconds는 delta 계산 구간 길이다(규격 60초 구간).
	WindowSeconds float64 `json:"window_seconds,omitempty"`
	// Connection은 규격 6번 연결 정보(pod_uid/pvc_uid/mount_path/workflow_uid/stage_id)다.
	Connection *SnapshotConnection `json:"connection,omitempty"`
	// Volumes는 PVC(마운트)별로 분리 수집된 지표다.
	Volumes []VolumeMetrics `json:"volumes,omitempty"`
	// NodeMetrics는 노드 단위(블록 디바이스) 지표다. 파드 값과 섞지 않는다.
	NodeMetrics *NodeMetrics `json:"node_metrics,omitempty"`
}

// StorageSnapshotMetrics는 수집 가능 여부를 보존하는 I/O 지표 묶음이다.
// 포인터 필드는 v2.9 확장(규격 v0.3 5·6번)으로, 수집기가 채우지 않으면 직렬화하지 않는다.
type StorageSnapshotMetrics struct {
	ReadIOPS                    MetricSample `json:"read_iops"`
	WriteIOPS                   MetricSample `json:"write_iops"`
	ReadThroughputBPS           MetricSample `json:"read_throughput_bps"`
	WriteThroughputBPS          MetricSample `json:"write_throughput_bps"`
	QueueDepth                  MetricSample `json:"queue_depth"`
	ReadWriteRatio              MetricSample `json:"read_write_ratio"`
	AverageIOSizeBytes          MetricSample `json:"average_io_size_bytes"`
	CacheHitRatio               MetricSample `json:"cache_hit_ratio"`
	RWAmplification             MetricSample `json:"rw_amplification"`
	RereadDiscardRatio          MetricSample `json:"reread_discard_ratio"`
	SmallFileRatio              MetricSample `json:"small_file_ratio"`
	MetadataOps                 MetricSample `json:"metadata_ops"`
	TempSpacePeakBytes          MetricSample `json:"temp_space_peak_bytes"`
	DecompressionExpansionRatio MetricSample `json:"decompression_expansion_ratio"`
	StorageWaitRatio            MetricSample `json:"storage_wait_ratio"`
	FsyncLatencyMS              MetricSample `json:"fsync_latency_ms"`

	AppReadBytes             *MetricSample `json:"app_read_bytes,omitempty"`
	AppWriteBytes            *MetricSample `json:"app_write_bytes,omitempty"`
	PagecacheMissReadBytes   *MetricSample `json:"pagecache_miss_read_bytes,omitempty"`
	DirtiedWriteBytes        *MetricSample `json:"dirtied_write_bytes,omitempty"`
	NetworkTransferBytes     *MetricSample `json:"network_transfer_bytes,omitempty"`
	IOWaitMS                 *MetricSample `json:"io_wait_ms,omitempty"`
	StageTransferBytes       *MetricSample `json:"stage_transfer_bytes,omitempty"`
	KueueWaitSeconds         *MetricSample `json:"kueue_wait_seconds,omitempty"`
	ConcurrentJobCount       *MetricSample `json:"concurrent_job_count,omitempty"`
	DeviceReadBytes          *MetricSample `json:"device_read_bytes,omitempty"`
	DeviceWriteBytes         *MetricSample `json:"device_write_bytes,omitempty"`
	AvgIOLatencyMS           *MetricSample `json:"avg_io_latency_ms,omitempty"`
	IOLatencyP95MS           *MetricSample `json:"io_latency_p95_ms,omitempty"`
	FsyncAvgLatencyMS        *MetricSample `json:"fsync_avg_latency_ms,omitempty"`
	ReaddirCount             *MetricSample `json:"readdir_count,omitempty"`
	GetattrCount             *MetricSample `json:"getattr_count,omitempty"`
	RandomReadRatio          *MetricSample `json:"random_read_ratio,omitempty"`
	MaxIOPS                  *MetricSample `json:"max_iops,omitempty"`
	MaxThroughputBytesPerSec *MetricSample `json:"max_throughput_bytes_per_sec,omitempty"`
	TierTotalBytes           *MetricSample `json:"tier_total_bytes,omitempty"`
	TierUsedBytes            *MetricSample `json:"tier_used_bytes,omitempty"`
	VolumeAvailableBytes     *MetricSample `json:"volume_available_bytes,omitempty"`
	VolumeUsedBytes          *MetricSample `json:"volume_used_bytes,omitempty"`
}

// MetricSample은 측정값이 없을 때 원인과 freshness를 값 대신 전달한다.
// Availability: available(실측) / partial(proxy 값, Reason 필수) / unavailable(값 없음).
// Quality는 값의 출처 신뢰도다: measured(실측), estimated(시나리오/추정), proxy(대체 지표), missing(미수집).
// Reason은 측정 불가·대체의 기능적 원인이다(예: "Lustre 미설치로 클라이언트 stats 없음").
// Scope는 값의 범위(pod/volume/node/workflow)로, 노드 값을 파드 값처럼 쓰지 않도록 구분한다.
type MetricSample struct {
	Value        *float64 `json:"value,omitempty"`
	Availability string   `json:"availability"`
	Quality      string   `json:"quality"`
	Stale        bool     `json:"stale"`
	Source       string   `json:"source"`
	Reason       string   `json:"reason,omitempty"`
	Scope        string   `json:"scope,omitempty"`
}

// TextSample은 문자열 식별자(storage_node_id 등)의 수집 가능 여부를 보존한다.
type TextSample struct {
	Value        string `json:"value,omitempty"`
	Availability string `json:"availability"`
	Quality      string `json:"quality"`
	Stale        bool   `json:"stale"`
	Source       string `json:"source"`
	Reason       string `json:"reason,omitempty"`
}

// SnapshotConnection은 규격 6번 연결 정보와 규격 1번 식별자다.
type SnapshotConnection struct {
	Namespace     string      `json:"namespace,omitempty"`
	PodUID        string      `json:"pod_uid,omitempty"`
	WorkflowUID   string      `json:"workflow_uid,omitempty"`
	StageID       string      `json:"stage_id,omitempty"`
	JobName       string      `json:"job_name,omitempty"`
	Volumes       []VolumeRef `json:"volumes,omitempty"`
	StorageNodeID *TextSample `json:"storage_node_id,omitempty"`
	RackID        *TextSample `json:"rack_id,omitempty"`
	LustreJobID   *TextSample `json:"lustre_job_id,omitempty"`
	FID           *TextSample `json:"fid,omitempty"`
}

// VolumeRef는 Pod가 마운트한 PVC 하나와 티어 판정 결과다.
type VolumeRef struct {
	PVC         string      `json:"pvc"`
	PVCUID      string      `json:"pvc_uid,omitempty"`
	MountPath   string      `json:"mount_path"`
	VolumeID    *TextSample `json:"volume_id,omitempty"`
	StorageTier string      `json:"storage_tier,omitempty"`
	TierSource  string      `json:"tier_source,omitempty"`
	Pool        string      `json:"pool,omitempty"`
	TierReason  string      `json:"tier_reason,omitempty"`
}

// VolumeMetrics는 마운트(PVC) 단위로 분리된 지표다.
type VolumeMetrics struct {
	PVC                   string                  `json:"pvc"`
	MountPath             string                  `json:"mount_path"`
	Metrics               map[string]MetricSample `json:"metrics,omitempty"`
	FileCountBySizeBucket *BucketSample           `json:"file_count_by_size_bucket,omitempty"`
	IOEvents              *EventSample            `json:"io_events,omitempty"`
}

// BucketSample은 file_count_by_size_bucket 결과다.
type BucketSample struct {
	Availability string           `json:"availability"`
	Source       string           `json:"source"`
	Reason       string           `json:"reason,omitempty"`
	Buckets      map[string]int64 `json:"buckets,omitempty"`
}

// EventSample은 io_events(파일 접근 이벤트) 유형별 건수다.
// LowerBound=true면 커널 이벤트 병합으로 실제 건수 이하일 수 있다.
type EventSample struct {
	Availability string           `json:"availability"`
	Source       string           `json:"source"`
	Reason       string           `json:"reason,omitempty"`
	LowerBound   bool             `json:"lower_bound,omitempty"`
	Counts       map[string]int64 `json:"counts,omitempty"`
}

// NodeMetrics는 노드 단위 블록 디바이스 지표다.
type NodeMetrics struct {
	Node       string                  `json:"node,omitempty"`
	Device     string                  `json:"device,omitempty"`
	Rotational bool                    `json:"rotational,omitempty"`
	Metrics    map[string]MetricSample `json:"metrics,omitempty"`
}
