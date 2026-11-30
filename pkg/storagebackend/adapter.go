package storagebackend

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Adapter names (STORAGE_BACKEND_ADAPTER values).
const (
	AdapterNone       = "none"
	AdapterStub       = "stub"
	AdapterMantaFS    = "mantafs"
	AdapterFlexA      = "flexa"
	AdapterLustre     = "lustre"
	AdapterGluesysAPI = "gluesys-api"
	AdapterPush       = "push"
)

// Data sources. Only SourceBackend (a real, connected adapter) counts as measured.
const (
	SourceStub    = "stub"
	SourceBackend = "backend"
)

// Hint statuses recorded for every hint call.
const (
	StatusSent         = "sent"          // delivered to a real backend (no adapter does this yet)
	StatusNotConnected = "not_connected" // adapter has no backend connection; nothing was sent
	StatusStub         = "stub"          // stub adapter: recorded locally, nothing was sent
	StatusError        = "error"         // adapter tried and failed
)

// Hint kinds (the verbs the orchestrator controllers use today).
const (
	HintPrepareDataset  = "prepare_dataset"
	HintReleaseDataset  = "release_dataset"
	HintReportPlacement = "report_pod_placement"
	HintReportUsage     = "report_dataset_usage"
)

// ErrNotConnected means the adapter has no connection to a real backend.
var ErrNotConnected = errors.New("storage backend adapter not connected")

// ErrNoFixture means the stub fixture has no entry for the requested volume/field.
var ErrNoFixture = errors.New("stub fixture has no entry")

// NotConnectedError carries the adapter name and the reason it cannot be used.
type NotConnectedError struct {
	Adapter string
	Reason  string
}

func (e *NotConnectedError) Error() string {
	return fmt.Sprintf("%s: %s adapter not connected: %s", ErrNotConnected.Error(), e.Adapter, e.Reason)
}

func (e *NotConnectedError) Is(target error) bool { return target == ErrNotConnected }

// Volume identifies a Kubernetes volume (Layer A facts the orchestrator already knows).
type Volume struct {
	Namespace, PVC, PV string
	StorageClass       string
	CSIDriver          string
	VolumeHandle       string
	Path               string
}

// Key is namespace/pvc.
func (v Volume) Key() string { return v.Namespace + "/" + v.PVC }

// Capabilities describes what an adapter can answer and whether it reaches a real backend.
type Capabilities struct {
	Adapter   string `json:"adapter"`
	Connected bool   `json:"connected"` // true only for a real backend connection
	TierRead  bool   `json:"tier_read"`
	VolumeIO  bool   `json:"volume_io"`
	Hints     bool   `json:"hints"`
	Reason    string `json:"reason,omitempty"`
}

// TierInfo is the backend's view of a volume's pool/tier.
type TierInfo struct {
	Volume     Volume    `json:"-"`
	Pool       string    `json:"pool,omitempty"`
	Tier       string    `json:"tier,omitempty"`
	Source     string    `json:"source"`
	ObservedAt time.Time `json:"observed_at,omitempty"`
	Note       string    `json:"note,omitempty"`
}

// IOStats is the backend's I/O telemetry for a volume over WindowSeconds.
type IOStats struct {
	ReadBytes     int64     `json:"read_bytes"`
	WriteBytes    int64     `json:"write_bytes"`
	ReadOps       int64     `json:"read_ops"`
	WriteOps      int64     `json:"write_ops"`
	WindowSeconds float64   `json:"window_seconds"`
	Source        string    `json:"source"`
	ObservedAt    time.Time `json:"observed_at,omitempty"`
	Note          string    `json:"note,omitempty"`
}

// HintRequest is a best-effort hint to the backend (prefetch/release/placement/usage/tier preference).
type HintRequest struct {
	Kind      string
	Workload  string
	Dataset   string
	Namespace string
	Node      string
	PVC, PV   string
	// Usage fields (report_dataset_usage). Callers fill them only with values they measured.
	BytesRead, BytesWritten int64
	AccessPattern           string
	Note                    string
}

// HintResult is the honest outcome of one hint call.
type HintResult struct {
	Adapter string    `json:"adapter"`
	Kind    string    `json:"kind"`
	Status  string    `json:"status"` // sent | not_connected | stub | error
	Reason  string    `json:"reason,omitempty"`
	Dataset string    `json:"dataset,omitempty"`
	At      time.Time `json:"at"`
}

// Adapter is the single Layer B storage backend interface.
type Adapter interface {
	Name() string
	Capabilities() Capabilities
	// TierOf returns the backend's pool/tier for a volume.
	TierOf(ctx context.Context, v Volume) (TierInfo, error)
	// VolumeIO returns the backend's I/O telemetry for a volume.
	VolumeIO(ctx context.Context, v Volume) (IOStats, error)
	// Hint delivers a best-effort hint. The result status is always set, also on error.
	Hint(ctx context.Context, req HintRequest) (HintResult, error)
	// QueryNodeStorage는 노드 로컬 스토리지 상태(티어별 용량·여유·성능, 스토리지 노드·랙)를 돌려준다
	// (v2.13 bundle 3 item 8). 값마다 품질(measured|estimated|missing)을 달고, 실측이 아니면 Reason 을 채운다.
	QueryNodeStorage(ctx context.Context, node string) (NodeStorage, error)
}

// IsMeasured reports whether data from source counts as measured. Only a real backend does.
func IsMeasured(source string) bool { return source == SourceBackend }
