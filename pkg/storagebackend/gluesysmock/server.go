// Package gluesysmock는 Gluesys 데이터 플레인 API의 **KETI 가정 모의 서버**다(v2.13).
//
// 경고: 이 패키지의 경로·필드·단위는 Gluesys 가 준 규격이 아니다. Gluesys API 문서를 아직 받지 못했으므로
// GLUESYS-INTEGRATION-REQUIREMENTS-v2.13.md 1a·1b·1d 의 "KETI 가 받을 수 있는 형식 예시"를 그대로 옮긴
// KETI 가정(assumed-api v0)이며, Gluesys 확인 후 바뀐다. 모든 응답은
//   - 헤더 X-KETI-Mock: assumed-api-v0
//   - 본문 data_origin="mock", api_assumption=<가정 문구>
//
// 를 달아 실제 데이터로 오인되지 않게 한다. 어댑터(storagebackend gluesys-mock)는 이 헤더가 없는 응답을 거부하므로
// 실제 Gluesys 엔드포인트(예: monitoring-dashboard)를 잘못 가리켜도 값을 읽거나 쓰지 않는다.
//
// 이 패키지는 storagebackend 를 import 하지 않는다(전송 규격과 내부 타입을 분리).
//
// 가정 경로(prefix /keti-assumed/v0):
//
//	GET  /info                               모의 서버 신원(어댑터 사전 확인용)
//	GET  /nodes/{node}/storage               노드 로컬 스토리지 상태(티어별 용량·여유·성능·캐시·대기열·지연, 스토리지 노드·랙)
//	GET  /volumes/{namespace}/{pvc}/tier     볼륨 현재 풀·티어
//	GET  /volumes/{namespace}/{pvc}/io       볼륨 I/O 카운터(구간)
//	POST /hints                              힌트(prepare/release dataset, placement, usage) 수신 기록
//	GET  /hints                              (모의 전용) 받은 힌트 목록 — nightly 검증용
//	GET  /healthz
//
// Author: KETI <keti@keti.re.kr>
// Created: 2026-10-29
package gluesysmock

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// 식별 상수.
const (
	Prefix         = "/keti-assumed/v0"
	HeaderMock     = "X-KETI-Mock"
	HeaderValue    = "assumed-api-v0"
	DataOrigin     = "mock"
	APIAssumption  = "KETI assumption (assumed-api v0), NOT a Gluesys-provided API; pending Gluesys confirmation (GLUESYS-INTEGRATION-REQUIREMENTS-v2.13 Q1-Q10)"
	defaultMockTag = "gluesys-mock"
)

// Envelope는 모든 응답에 붙는 모의 표시다.
type Envelope struct {
	DataOrigin    string `json:"data_origin"`
	APIAssumption string `json:"api_assumption"`
}

func envelope() Envelope { return Envelope{DataOrigin: DataOrigin, APIAssumption: APIAssumption} }

// Info는 GET /info 응답이다.
type Info struct {
	Envelope
	Server string `json:"server"`
	Mock   bool   `json:"mock"`
}

// Tier는 노드 티어 하나(가정 필드; 값이 없으면 null).
type Tier struct {
	Tier             string   `json:"tier"`
	Pool             string   `json:"pool,omitempty"`
	CapacityBytes    *int64   `json:"capacity_bytes"`
	FreeBytes        *int64   `json:"free_bytes"`
	MaxIOPS          *int64   `json:"max_iops"`
	MaxThroughputBps *int64   `json:"max_throughput_bps"`
	CacheHitRatio    *float64 `json:"cache_hit_ratio"`
	QueueDepth       *int64   `json:"queue_depth"`
	LatencyMs        *float64 `json:"latency_ms"`
}

// NodeStorage는 GET /nodes/{node}/storage 응답이다.
type NodeStorage struct {
	Envelope
	Node          string    `json:"node"`
	StorageNodeID string    `json:"storage_node_id,omitempty"`
	RackID        string    `json:"rack_id,omitempty"`
	ObservedAt    time.Time `json:"observed_at"`
	Tiers         []Tier    `json:"tiers"`
}

// VolumeTier는 GET /volumes/{ns}/{pvc}/tier 응답이다.
type VolumeTier struct {
	Envelope
	Namespace  string    `json:"namespace"`
	PVC        string    `json:"pvc"`
	Pool       string    `json:"pool"`
	Tier       string    `json:"tier"`
	ObservedAt time.Time `json:"observed_at"`
}

// VolumeIO는 GET /volumes/{ns}/{pvc}/io 응답이다.
type VolumeIO struct {
	Envelope
	Namespace     string    `json:"namespace"`
	PVC           string    `json:"pvc"`
	ReadBytes     int64     `json:"read_bytes"`
	WriteBytes    int64     `json:"write_bytes"`
	ReadOps       int64     `json:"read_ops"`
	WriteOps      int64     `json:"write_ops"`
	WindowSeconds float64   `json:"window_seconds"`
	ObservedAt    time.Time `json:"observed_at"`
}

// Hint는 POST /hints 요청 본문이다.
type Hint struct {
	Kind          string `json:"kind"`
	Workload      string `json:"workload,omitempty"`
	Dataset       string `json:"dataset,omitempty"`
	Namespace     string `json:"namespace,omitempty"`
	Node          string `json:"node,omitempty"`
	PVC           string `json:"pvc,omitempty"`
	PV            string `json:"pv,omitempty"`
	BytesRead     int64  `json:"bytes_read,omitempty"`
	BytesWritten  int64  `json:"bytes_written,omitempty"`
	AccessPattern string `json:"access_pattern,omitempty"`
	Note          string `json:"note,omitempty"`
}

// HintAck는 POST /hints 응답이다.
type HintAck struct {
	Envelope
	Accepted bool   `json:"accepted"`
	ID       string `json:"id"`
}

// HintList는 GET /hints 응답이다.
type HintList struct {
	Envelope
	Hints []Hint `json:"hints"`
}

// ErrorBody는 오류 응답이다.
type ErrorBody struct {
	Envelope
	Error string `json:"error"`
}

// Fixture는 모의 값 파일 형식이다(MOCK_FIXTURE). 값은 KETI 가 지어낸 시험 값이다.
type Fixture struct {
	Note string `json:"note"`
	// DefaultNode는 Nodes 에 없는 노드에 돌려줄 값이다. nil 이면 404.
	DefaultNode *FixtureNode           `json:"default_node,omitempty"`
	Nodes       map[string]FixtureNode `json:"nodes,omitempty"`
	// Volumes 키 = namespace/pvc.
	Volumes map[string]FixtureVolume `json:"volumes,omitempty"`
	// DefaultVolume은 Volumes 에 없는 볼륨에 돌려줄 값이다. nil 이면 404.
	DefaultVolume *FixtureVolume `json:"default_volume,omitempty"`
}

// FixtureNode는 노드 하나의 모의 값이다.
type FixtureNode struct {
	StorageNodeID string `json:"storage_node_id,omitempty"`
	RackID        string `json:"rack_id,omitempty"`
	Tiers         []Tier `json:"tiers"`
}

// FixtureVolume은 볼륨 하나의 모의 값이다.
type FixtureVolume struct {
	Pool string    `json:"pool"`
	Tier string    `json:"tier"`
	IO   *VolumeIO `json:"io,omitempty"`
}

func i64(v int64) *int64     { return &v }
func f64(v float64) *float64 { return &v }

// DefaultFixture는 파일 없이 쓸 수 있는 모의 값이다(가정 풀 이름 nvmepool/coldpool = configs/tier-mapping-v1.yaml 의 KETI 가정).
func DefaultFixture() Fixture {
	return Fixture{
		Note: "MOCK values invented by KETI for nightly verification; NOT measured from any Gluesys/Lustre system",
		DefaultNode: &FixtureNode{
			StorageNodeID: "mock-oss-1", RackID: "mock-rack-a",
			Tiers: []Tier{
				{Tier: "NVME", Pool: "nvmepool", CapacityBytes: i64(4 << 40), FreeBytes: i64(1 << 40), MaxIOPS: i64(500000),
					MaxThroughputBps: i64(8 << 30), CacheHitRatio: f64(0.82), QueueDepth: i64(4), LatencyMs: f64(0.4)},
				{Tier: "HDD", Pool: "coldpool", CapacityBytes: i64(64 << 40), FreeBytes: i64(40 << 40), MaxIOPS: i64(4000),
					MaxThroughputBps: i64(1 << 30), CacheHitRatio: nil, QueueDepth: i64(12), LatencyMs: f64(8.5)},
			},
		},
		DefaultVolume: &FixtureVolume{Pool: "coldpool", Tier: "HDD",
			IO: &VolumeIO{ReadBytes: 10 << 20, WriteBytes: 2 << 20, ReadOps: 640, WriteOps: 128, WindowSeconds: 60}},
	}
}

// LoadFixture는 파일을 읽는다(빈 경로 = DefaultFixture).
func LoadFixture(path string) (Fixture, error) {
	if strings.TrimSpace(path) == "" {
		return DefaultFixture(), nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Fixture{}, fmt.Errorf("mock fixture: %w", err)
	}
	var fx Fixture
	if err := json.Unmarshal(b, &fx); err != nil {
		return Fixture{}, fmt.Errorf("mock fixture %s: %w", path, err)
	}
	return fx, nil
}

// Server는 모의 API 핸들러다.
type Server struct {
	fx  Fixture
	now func() time.Time

	mu    sync.Mutex
	hints []Hint
	seq   int
	// Requests는 경로 종류별 요청 수다(nightly 로그용).
	requests map[string]int
}

// NewServer는 fx 로 모의 서버를 만든다(now nil = time.Now).
func NewServer(fx Fixture, now func() time.Time) *Server {
	if now == nil {
		now = time.Now
	}
	return &Server{fx: fx, now: now, requests: map[string]int{}}
}

// Requests는 경로 종류별 요청 수 사본이다.
func (s *Server) Requests() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]int, len(s.requests))
	for k, v := range s.requests {
		out[k] = v
	}
	return out
}

// Hints는 받은 힌트 사본이다.
func (s *Server) Hints() []Hint {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Hint(nil), s.hints...)
}

func (s *Server) count(kind string) {
	s.mu.Lock()
	s.requests[kind]++
	s.mu.Unlock()
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set(HeaderMock, HeaderValue)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, ErrorBody{Envelope: envelope(), Error: msg})
}

// ServeHTTP는 가정 경로를 처리한다.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		s.count("healthz")
		writeJSON(w, http.StatusOK, Info{Envelope: envelope(), Server: defaultMockTag, Mock: true})
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, Prefix)
	if !ok {
		writeErr(w, http.StatusNotFound, "unknown path (mock serves "+Prefix+"/...)")
		return
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	switch {
	case len(parts) == 1 && parts[0] == "info" && r.Method == http.MethodGet:
		s.count("info")
		writeJSON(w, http.StatusOK, Info{Envelope: envelope(), Server: defaultMockTag, Mock: true})
	case len(parts) == 3 && parts[0] == "nodes" && parts[2] == "storage" && r.Method == http.MethodGet:
		s.count("node_storage")
		s.nodeStorage(w, parts[1])
	case len(parts) == 4 && parts[0] == "volumes" && (parts[3] == "tier" || parts[3] == "io") && r.Method == http.MethodGet:
		s.count("volume_" + parts[3])
		s.volume(w, parts[1], parts[2], parts[3])
	case len(parts) == 1 && parts[0] == "hints" && r.Method == http.MethodPost:
		s.count("hint_post")
		s.postHint(w, r)
	case len(parts) == 1 && parts[0] == "hints" && r.Method == http.MethodGet:
		s.count("hint_list")
		writeJSON(w, http.StatusOK, HintList{Envelope: envelope(), Hints: s.Hints()})
	default:
		writeErr(w, http.StatusNotFound, "unknown path or method")
	}
}

func (s *Server) nodeStorage(w http.ResponseWriter, node string) {
	fn, ok := s.fx.Nodes[node]
	if !ok {
		if s.fx.DefaultNode == nil {
			writeErr(w, http.StatusNotFound, "node "+node+" not in mock fixture")
			return
		}
		fn = *s.fx.DefaultNode
	}
	writeJSON(w, http.StatusOK, NodeStorage{Envelope: envelope(), Node: node, StorageNodeID: fn.StorageNodeID, RackID: fn.RackID,
		ObservedAt: s.now().UTC(), Tiers: append([]Tier(nil), fn.Tiers...)})
}

func (s *Server) volume(w http.ResponseWriter, ns, pvc, what string) {
	v, ok := s.fx.Volumes[ns+"/"+pvc]
	if !ok {
		if s.fx.DefaultVolume == nil {
			writeErr(w, http.StatusNotFound, "volume "+ns+"/"+pvc+" not in mock fixture")
			return
		}
		v = *s.fx.DefaultVolume
	}
	now := s.now().UTC()
	if what == "tier" {
		writeJSON(w, http.StatusOK, VolumeTier{Envelope: envelope(), Namespace: ns, PVC: pvc, Pool: v.Pool, Tier: v.Tier, ObservedAt: now})
		return
	}
	if v.IO == nil {
		writeErr(w, http.StatusNotFound, "volume "+ns+"/"+pvc+" has no io in mock fixture")
		return
	}
	io := *v.IO
	io.Envelope, io.Namespace, io.PVC, io.ObservedAt = envelope(), ns, pvc, now
	writeJSON(w, http.StatusOK, io)
}

func (s *Server) postHint(w http.ResponseWriter, r *http.Request) {
	var h Hint
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&h); err != nil {
		writeErr(w, http.StatusBadRequest, "bad hint body: "+err.Error())
		return
	}
	if strings.TrimSpace(h.Kind) == "" {
		writeErr(w, http.StatusBadRequest, "hint kind required")
		return
	}
	s.mu.Lock()
	s.seq++
	id := fmt.Sprintf("mock-hint-%d", s.seq)
	s.hints = append(s.hints, h)
	if len(s.hints) > 1000 {
		s.hints = append([]Hint(nil), s.hints[len(s.hints)-1000:]...)
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusAccepted, HintAck{Envelope: envelope(), Accepted: true, ID: id})
}
