package types

import "time"

// CachingRequest represents a request to cache data for AI workloads
// 글로벌 캐싱: Manta 스토리지 티어 간 데이터 캐싱
type CachingRequest struct {
	// SourcePVC is the PVC containing data to cache
	SourcePVC string `json:"source_pvc" binding:"required"`

	// SourceNamespace is the namespace of the source PVC
	SourceNamespace string `json:"source_namespace" binding:"required"`

	// SourcePath is the path within the PVC to cache (optional, default: "/")
	SourcePath string `json:"source_path,omitempty"`

	// TargetTier is the storage tier to cache data to
	// Options: "nvme" (fastest), "ssd" (fast), "hdd" (slow), "auto" (policy decides)
	TargetTier StorageTier `json:"target_tier" binding:"required"`

	// CacheSize, when given, is the cache claim's requested size (a quantity >= the source claim's request);
	// empty => the source claim's requested size (v2.13 item 7: no size is invented).
	CacheSize string `json:"cache_size,omitempty"`

	// CachePolicy defines the eviction policy
	// Options: "lru" (Least Recently Used), "lfu" (Least Frequently Used), "fifo", "ttl"
	CachePolicy CacheEvictionPolicy `json:"cache_policy,omitempty"` // default: "lru"

	// TTL is time-to-live for cached data (only used with "ttl" policy)
	TTLSeconds int64 `json:"ttl_seconds,omitempty"` // default: 3600 (1 hour)

	// Priority determines cache priority (higher = more important)
	Priority int32 `json:"priority,omitempty"` // default: 0

	// Prefetch is accepted for compatibility and ignored: every cache is created by copying the source claim (v2.13 item 7).
	Prefetch bool `json:"prefetch,omitempty"`

	// WorkloadSelector targets specific workloads that will use this cache
	WorkloadSelector *WorkloadSelector `json:"workload_selector,omitempty"`

	// Reason for caching (for auditing)
	Reason string `json:"reason,omitempty"`

	// v2.13 item 7: KETI-local cache = a copy of the source claim into a new cache claim on the target tier.
	// WorkloadName names the cache claim (BuildPVCName(workload, cache) = "<workload>-cache"); empty => "<source_pvc>-cache".
	WorkloadName string `json:"workload_name,omitempty"`
	// WorkloadPod is the running pod that reads the source claim (the copy pod is placed on its node so a
	// ReadWriteOnce source can be mounted read-only next to it). Optional.
	WorkloadPod string `json:"workload_pod,omitempty"`
	// TraceID ties the [P6] caching line to the workload trace (optional).
	TraceID string `json:"trace_id,omitempty"`
}

// WorkloadSelector selects workloads that will benefit from this cache
type WorkloadSelector struct {
	// Namespace to target
	Namespace string `json:"namespace,omitempty"`

	// Labels to match workloads
	Labels map[string]string `json:"labels,omitempty"`

	// WorkloadNames are specific workload names
	WorkloadNames []string `json:"workload_names,omitempty"`
}

// StorageTier represents a storage tier in Manta cluster
type StorageTier string

const (
	// TierNVMe is NVMe-based high-performance storage
	TierNVMe StorageTier = "nvme"

	// TierSSD is SSD-based fast storage
	TierSSD StorageTier = "ssd"

	// TierHDD is HDD-based high-capacity storage
	TierHDD StorageTier = "hdd"

	// TierS3 is S3 object-based archiving storage
	TierS3 StorageTier = "s3"

	// TierAuto lets the policy engine decide the best tier
	TierAuto StorageTier = "auto"
)

// CacheEvictionPolicy defines how cache entries are evicted
type CacheEvictionPolicy string

const (
	// PolicyLRU evicts least recently used entries
	PolicyLRU CacheEvictionPolicy = "lru"

	// PolicyLFU evicts least frequently used entries
	PolicyLFU CacheEvictionPolicy = "lfu"

	// PolicyFIFO evicts oldest entries first
	PolicyFIFO CacheEvictionPolicy = "fifo"

	// PolicyTTL evicts entries after time-to-live expires
	PolicyTTL CacheEvictionPolicy = "ttl"
)

// CachingResponse represents the response after initiating caching
type CachingResponse struct {
	CacheID string        `json:"cache_id"`
	Status  CachingStatus `json:"status"`
	Message string        `json:"message,omitempty"`
	Details *CacheDetails `json:"details,omitempty"`
}

// CachingStatus represents the status of a caching operation
type CachingStatus string

const (
	CachingStatusPending  CachingStatus = "pending"
	CachingStatusLoading  CachingStatus = "loading"  // Data being loaded into cache
	CachingStatusActive   CachingStatus = "active"   // Cache is active and serving
	CachingStatusEvicting CachingStatus = "evicting" // Cache is being evicted
	CachingStatusInactive CachingStatus = "inactive" // Cache is disabled
	CachingStatusFailed   CachingStatus = "failed"
)

// CacheDetails contains detailed information about a cache
type CacheDetails struct {
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`

	// Source information
	SourcePVC       string `json:"source_pvc"`
	SourceNamespace string `json:"source_namespace"`
	SourcePath      string `json:"source_path"`
	SourceSizeBytes int64  `json:"source_size_bytes"`

	// Cache configuration
	TargetTier     StorageTier         `json:"target_tier"`
	CachePolicy    CacheEvictionPolicy `json:"cache_policy"`
	CacheSizeBytes int64               `json:"cache_size_bytes"`
	TTLSeconds     int64               `json:"ttl_seconds,omitempty"`
	Priority       int32               `json:"priority"`

	// Cache statistics
	Stats *CacheStats `json:"stats,omitempty"`

	// Error message if failed
	ErrorMessage string `json:"error_message,omitempty"`

	// v2.13 item 7: the copy action and its measured result.
	WorkloadName      string           `json:"workload_name,omitempty"`
	WorkloadPod       string           `json:"workload_pod,omitempty"`
	CacheClaim        string           `json:"cache_claim,omitempty"`         // <namespace>/<name>
	CacheStorageClass string           `json:"cache_storage_class,omitempty"` // from the tier mapping (provisioning.tier_storage_classes)
	CacheClaimPhase   string           `json:"cache_claim_phase,omitempty"`
	CopyPod           string           `json:"copy_pod,omitempty"`
	Copy              *CacheCopyResult `json:"copy,omitempty"`
	// WorkloadMount states that the cache claim is NOT mounted into the running workload.
	WorkloadMount string `json:"workload_mount,omitempty"`
	// WorkloadEffect is "not_judged: ..." — the workload-level I/O effect needs the cache mounted (restart/migration).
	WorkloadEffect string            `json:"workload_effect,omitempty"`
	EffectState    string            `json:"effect_state,omitempty"`
	Effect         *OperatorEffectV1 `json:"effect,omitempty"`

	// v2.13 bundle 3 item 5: 복사 파드에 건 CPU·대역폭 상한(MIGRATION_WORK_CAPS_ENABLED=true 일 때만).
	WorkCaps *WorkCapsRecord `json:"work_caps,omitempty"`
}

// CacheCopyResult is the measured result of copying the source claim into the cache claim (printed as JSON by the copy pod).
type CacheCopyResult struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
	// CopySeconds / VerifySeconds are measured inside the copy pod (monotonic clock).
	CopySeconds   float64 `json:"copy_seconds"`
	VerifySeconds float64 `json:"verify_seconds"`
	// ThroughputBytesPerSec = Bytes / CopySeconds (copy phase only); 0 when CopySeconds is 0.
	ThroughputBytesPerSec float64 `json:"throughput_bytes_per_sec"`
	// Manifests: sha256 of the sorted lines "<relative path>\t<size>\t<sha256>\n" of every regular file, computed while
	// copying (source side) and again by re-reading the cache side.
	SourceManifestSHA256 string   `json:"source_manifest_sha256"`
	CacheManifestSHA256  string   `json:"cache_manifest_sha256"`
	MismatchedFiles      int64    `json:"mismatched_files"`
	MismatchExamples     []string `json:"mismatch_examples,omitempty"`
	Verified             bool     `json:"verified"`
	VerifyMethod         string   `json:"verify_method,omitempty"`
	Image                string   `json:"image,omitempty"`
	Node                 string   `json:"node,omitempty"`
	// PodSeconds is the wall time from copy pod creation to the result (orchestrator clock; includes scheduling + image start).
	PodSeconds float64 `json:"pod_seconds,omitempty"`
	Error      string  `json:"error,omitempty"`
}

// CacheSourceClaim is the live view of a claim the caching operator reads.
type CacheSourceClaim struct {
	Namespace    string   `json:"namespace"`
	Name         string   `json:"name"`
	Phase        string   `json:"phase"`
	StorageClass string   `json:"storage_class,omitempty"`
	Size         string   `json:"size,omitempty"` // spec.resources.requests.storage
	AccessModes  []string `json:"access_modes,omitempty"`
}

// CacheCopySpec is one copy-pod run.
type CacheCopySpec struct {
	Namespace  string
	SourcePVC  string
	CachePVC   string
	SourcePath string // path inside the source claim ("/" = whole claim)
	PodName    string
	Node       string // optional: required node affinity (the workload's node)
	JobID      string
	TraceID    string
	Timeout    time.Duration
}

// CacheStats contains cache statistics. v2.13 item 7: only what the copy measured is kept. Hit/miss counts, read/write
// throughput, IOPS and latency of cache use are NOT measured (the cache claim is not mounted into the workload and
// there is no data-plane telemetry), so they are not reported as numbers; HitStats says so.
type CacheStats struct {
	// Data statistics (bytes measured by the copy pod)
	CachedDataBytes  int64 `json:"cached_data_bytes"`  // verified bytes held in the cache claim
	EvictedDataBytes int64 `json:"evicted_data_bytes"` // verified bytes of cache claims this job deleted
	LoadedDataBytes  int64 `json:"loaded_data_bytes"`  // bytes copied into the cache claim

	// HitStats is "not measured: ..." (no hit/request telemetry exists).
	HitStats string `json:"hit_stats"`

	LastEvictionTime *time.Time `json:"last_eviction_time,omitempty"`
}

// CachingMetrics contains overall caching system metrics.
// v2.13 item 7: no hit ratio, throughput, IOPS or "estimated savings" — none of these are measured (the former
// EstimatedIOSavedBytes = hits*1MB and EstimatedTimeSavedMs = hits*10 were invented from a counter that was never incremented).
type CachingMetrics struct {
	TotalCaches      int64 `json:"total_caches"`
	ActiveCaches     int64 `json:"active_caches"`
	TotalCachedBytes int64 `json:"total_cached_bytes"` // sum of verified copied bytes of active caches

	// VerifiedCopies counts caches whose copy was verified (cache manifest == source manifest).
	VerifiedCopies int64 `json:"verified_copies"`

	// Tier distribution
	NVMeCacheCount int64 `json:"nvme_cache_count"`
	SSDCacheCount  int64 `json:"ssd_cache_count"`
	HDDCacheCount  int64 `json:"hdd_cache_count"`

	// HitStats is "not measured: ..." (no cache hit/request telemetry exists).
	HitStats string `json:"hit_stats"`
}

// TierMigrationRequest represents a request to migrate data between tiers
// 티어 마이그레이션: 데이터를 다른 스토리지 계층으로 이동
type TierMigrationRequest struct {
	// CacheID is the cache to migrate
	CacheID string `json:"cache_id" binding:"required"`

	// TargetTier is the new storage tier
	TargetTier StorageTier `json:"target_tier" binding:"required"`

	// Reason for migration
	Reason string `json:"reason,omitempty"`
}

// CacheWarmupRequest represents a request to pre-warm cache
// 캐시 프리페치: 데이터를 미리 캐시에 로드
type CacheWarmupRequest struct {
	// CacheID is the cache to warm up
	CacheID string `json:"cache_id" binding:"required"`

	// Paths are specific paths to prefetch (optional)
	Paths []string `json:"paths,omitempty"`

	// Pattern is a glob pattern to match files (e.g., "*.tfrecord")
	Pattern string `json:"pattern,omitempty"`

	// Async runs warmup in background
	Async bool `json:"async,omitempty"`
}

// CachePolicyDecision represents a decision from the policy engine
// 정책 엔진으로부터 받은 캐싱 결정
type CachePolicyDecision struct {
	// Action to take
	Action CachePolicyAction `json:"action"`

	// TargetCacheID is the cache to act on
	TargetCacheID string `json:"target_cache_id,omitempty"`

	// TargetTier for tier migration
	TargetTier StorageTier `json:"target_tier,omitempty"`

	// Priority of this decision
	Priority int32 `json:"priority"`

	// Probability from the policy model
	Probability float64 `json:"probability"`

	// Horizon is the prediction time window
	Horizon string `json:"horizon"` // e.g., "30min", "60min"

	// Reason for the decision
	Reason string `json:"reason"`
}

// CachePolicyAction defines actions the policy engine can decide
type CachePolicyAction string

const (
	// ActionCreateCache creates a new cache
	ActionCreateCache CachePolicyAction = "create_cache"

	// ActionEvictCache evicts an existing cache
	ActionEvictCache CachePolicyAction = "evict_cache"

	// ActionMigrateTier migrates cache to different tier
	ActionMigrateTier CachePolicyAction = "migrate_tier"

	// ActionWarmupCache pre-warms cache with data
	ActionWarmupCache CachePolicyAction = "warmup_cache"

	// ActionNoAction takes no action
	ActionNoAction CachePolicyAction = "no_action"
)
