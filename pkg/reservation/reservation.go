// Package reservation implements the v2.13 soft reservation (two-phase commit) used by migrations:
// PREPARE holds the moved pod's requests on the destination node before anything is created there,
// COMMIT marks the hold once the moved workload runs on that node, RELEASE ends it (move complete,
// failure, rollback) and EXPIRE ends it by TTL. Records are labelled ConfigMaps so the scheduler can
// subtract other workloads' active reservations in its Filter phase.
//
// Created: 2026-10-23
package reservation

import (
	"encoding/json"
	"reflect"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// APIVersion is the payload schema shared with the scheduler's reservation reader.
const APIVersion = "keti.apollo/reservation-v1"

const (
	// ConfigMapLabel marks reservation ConfigMaps (value "true"); the scheduler watches this selector.
	ConfigMapLabel = "keti.apollo/reservation"
	// StateLabel mirrors the state for kubectl filtering.
	StateLabel = "keti.apollo/reservation-state"
	// NodeLabel mirrors the reserved node.
	NodeLabel = "keti.apollo/reservation-node"
	// PodLabel is set on the moved pod (template). The scheduler and the fit check do not penalise
	// that pod by its own reservation, and stop counting the reservation once the pod is on the node.
	PodLabel = "keti.apollo/reservation-id"
	// DataKey holds the JSON payload.
	DataKey = "reservation.json"
	// DefaultRackLabel is the node label used for the same-rack fallback when none is configured.
	// The platform defines no rack label of its own (rack_id is unmeasured), so the key is configurable.
	DefaultRackLabel = "topology.kubernetes.io/zone"
	// GPUResource is the extended resource counted as gpu.
	GPUResource corev1.ResourceName = "nvidia.com/gpu"
	// SchedulerStageIDPrefix는 스케줄러 단계 연속 배치(stagecontinuity.go)가 발급하는 예약 id 접두사다.
	// 이 기록의 수명(만료·삭제)은 스케줄러 GC가 맡는다.
	SchedulerStageIDPrefix = "rsv-stage-"
	// workflowUIDField는 스케줄러 단계 예약만 갖는 필드다(오케스트레이터 기록에는 없다).
	workflowUIDField = "workflow_uid"
)

// State is the reservation lifecycle state.
type State string

const (
	StatePrepared  State = "prepared"
	StateCommitted State = "committed"
	StateReleased  State = "released"
	StateExpired   State = "expired"
)

// Placement records how the node was chosen.
const (
	PlacementSameNode = "same-node"
	PlacementSameRack = "same-rack"
)

// Resources are the moved pod's requests held by the reservation.
type Resources struct {
	CPUMilli    int64 `json:"cpu_milli"`
	MemoryBytes int64 `json:"memory_bytes"`
	GPU         int64 `json:"gpu"`
}

// Transition is one state change.
type Transition struct {
	State  State     `json:"state"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
}

// Reservation is one soft reservation record.
type Reservation struct {
	APIVersion  string       `json:"api_version"`
	ID          string       `json:"id"`
	Namespace   string       `json:"namespace"`
	Workload    string       `json:"workload,omitempty"`
	WorkloadKey string       `json:"workload_key"`
	TraceID     string       `json:"trace_id,omitempty"`
	MigrationID string       `json:"migration_id,omitempty"`
	Node        string       `json:"node"`
	PlannedNode string       `json:"planned_node,omitempty"`
	SourceNode  string       `json:"source_node,omitempty"`
	Placement   string       `json:"placement,omitempty"`
	Resources   Resources    `json:"resources"`
	State       State        `json:"state"`
	CreatedAt   time.Time    `json:"created_at"`
	ExpiresAt   time.Time    `json:"expires_at"`
	UpdatedAt   time.Time    `json:"updated_at"`
	Reason      string       `json:"reason,omitempty"`
	History     []Transition `json:"history,omitempty"`
	// Unknown은 이 구조체에 없는 JSON 필드(예: 스케줄러 단계 예약의 workflow_uid, stage_id,
	// next_stages, rack, rack_label)를 원문 그대로 담아, 기록을 다시 쓸 때 잃지 않게 한다.
	Unknown map[string]json.RawMessage `json:"-"`
}

// Active reports whether the reservation still holds capacity at now (prepared|committed and not expired).
func (r *Reservation) Active(now time.Time) bool {
	if r == nil {
		return false
	}
	return (r.State == StatePrepared || r.State == StateCommitted) && now.Before(r.ExpiresAt)
}

// Terminal reports a released or expired record.
func (r *Reservation) Terminal() bool {
	return r != nil && (r.State == StateReleased || r.State == StateExpired)
}

// OwnedByScheduler는 스케줄러가 쓴 단계 예약(id 접두사 rsv-stage-, 또는 workflow_uid 보유)인지 알려준다.
// 오케스트레이터 GC는 이 기록을 건드리지 않지만, 빈 용량 계산에서는 다른 워크로드 예약으로 계속 센다.
func (r *Reservation) OwnedByScheduler() bool {
	if r == nil {
		return false
	}
	if strings.HasPrefix(r.ID, SchedulerStageIDPrefix) {
		return true
	}
	raw, ok := r.Unknown[workflowUIDField]
	if !ok {
		return false
	}
	var uid string
	if err := json.Unmarshal(raw, &uid); err != nil {
		return len(raw) > 0 && string(raw) != "null"
	}
	return strings.TrimSpace(uid) != ""
}

func (r *Reservation) clone() *Reservation {
	if r == nil {
		return nil
	}
	c := *r
	c.History = append([]Transition(nil), r.History...)
	if r.Unknown != nil {
		c.Unknown = make(map[string]json.RawMessage, len(r.Unknown))
		for k, v := range r.Unknown {
			c.Unknown[k] = append(json.RawMessage(nil), v...)
		}
	}
	return &c
}

// knownFields는 Reservation 구조체가 직접 다루는 JSON 키 집합이다(Unknown 분리용).
var knownFields = func() map[string]bool {
	out := map[string]bool{}
	t := reflect.TypeOf(Reservation{})
	for i := 0; i < t.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if name != "" && name != "-" {
			out[name] = true
		}
	}
	return out
}()

// unmarshalPayload는 기록을 구조체로 읽고, 구조체에 없는 필드는 Unknown에 원문 그대로 남긴다.
func unmarshalPayload(data []byte) (*Reservation, error) {
	var r Reservation
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		return nil, err
	}
	for k, v := range all {
		if knownFields[k] {
			continue
		}
		if r.Unknown == nil {
			r.Unknown = map[string]json.RawMessage{}
		}
		r.Unknown[k] = v
	}
	return &r, nil
}

// marshalPayload는 구조체 필드를 쓰고 Unknown 필드를 덧붙인다(같은 키는 구조체 값이 우선).
// 다른 소유자(스케줄러)가 넣은 필드가 오케스트레이터의 재기록으로 사라지지 않게 한다.
func marshalPayload(r *Reservation) ([]byte, error) {
	known, err := json.Marshal(r)
	if err != nil || len(r.Unknown) == 0 {
		return known, err
	}
	var merged map[string]json.RawMessage
	if err := json.Unmarshal(known, &merged); err != nil {
		return nil, err
	}
	for k, v := range r.Unknown {
		if _, ok := merged[k]; ok || knownFields[k] {
			continue
		}
		merged[k] = v
	}
	return json.Marshal(merged)
}

// WorkloadKey is namespace + trace id (or the workload name when no trace exists).
func WorkloadKey(namespace, traceID, workload string) string {
	id := traceID
	if id == "" {
		id = workload
	}
	return namespace + "/" + id
}

// ResourcesFromPodSpec sums effective requests (requests, else limits — Kubernetes defaults requests
// from limits) of the containers include() accepts, max'ed with init containers, plus overhead.
// include == nil accepts every container.
func ResourcesFromPodSpec(spec *corev1.PodSpec, include func(name string) bool) Resources {
	if spec == nil {
		return Resources{}
	}
	var out Resources
	for i := range spec.Containers {
		c := &spec.Containers[i]
		if include != nil && !include(c.Name) {
			continue
		}
		r := containerResources(c)
		out.CPUMilli += r.CPUMilli
		out.MemoryBytes += r.MemoryBytes
		out.GPU += r.GPU
	}
	for i := range spec.InitContainers {
		r := containerResources(&spec.InitContainers[i])
		if r.CPUMilli > out.CPUMilli {
			out.CPUMilli = r.CPUMilli
		}
		if r.MemoryBytes > out.MemoryBytes {
			out.MemoryBytes = r.MemoryBytes
		}
		if r.GPU > out.GPU {
			out.GPU = r.GPU
		}
	}
	if spec.Overhead != nil {
		out.CPUMilli += spec.Overhead.Cpu().MilliValue()
		out.MemoryBytes += spec.Overhead.Memory().Value()
	}
	return out
}

func containerResources(c *corev1.Container) Resources {
	pick := func(name corev1.ResourceName) resource.Quantity {
		if q, ok := c.Resources.Requests[name]; ok {
			return q
		}
		if q, ok := c.Resources.Limits[name]; ok {
			return q
		}
		return resource.Quantity{}
	}
	cpu, mem, gpu := pick(corev1.ResourceCPU), pick(corev1.ResourceMemory), pick(GPUResource)
	return Resources{CPUMilli: cpu.MilliValue(), MemoryBytes: mem.Value(), GPU: gpu.Value()}
}

func (r Resources) sub(o Resources) Resources {
	return Resources{CPUMilli: r.CPUMilli - o.CPUMilli, MemoryBytes: r.MemoryBytes - o.MemoryBytes, GPU: r.GPU - o.GPU}
}

func (r Resources) add(o Resources) Resources {
	return Resources{CPUMilli: r.CPUMilli + o.CPUMilli, MemoryBytes: r.MemoryBytes + o.MemoryBytes, GPU: r.GPU + o.GPU}
}
