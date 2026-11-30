package storagebackend

// v2.13 Gluesys 모의 API 어댑터(STORAGE_BACKEND_ADAPTER=gluesys-mock, 기본 끔).
//
// Gluesys 데이터 플레인 API 규격을 아직 받지 못했다. 이 어댑터는 KETI 가 가정한 API(assumed-api v0,
// pkg/storagebackend/gluesysmock 참조)를 쓰는 **모의 서버에만** 붙어 소비자 경로(NodeStorageState writer,
// 티어 조회, I/O, 힌트)를 미리 개발·nightly 검증하기 위한 것이다. 실제 Gluesys 어댑터가 아니다.
//
// 정직 규칙:
//   - 모든 값은 source=mock, 필드 품질 quality=mock(값이 없으면 missing)이다. 기본 정책에서 mock 은 실측이 아니다
//     (IsMeasured/TierAvailability/IOAvailability 모두 unavailable). 스케줄러는 source=backend 만 쓰므로 영향 없다.
//   - 실측처럼 쓰려면 시험 전용 스위치 STORAGE_BACKEND_MOCK_AS_MEASURED=true (어댑터가 gluesys-mock 일 때만) 를
//     읽은 MeasuredPolicy 를 소비자가 명시적으로 넘겨야 한다. 기본 경로는 이 스위치를 읽지 않는다.
//   - 실제 Gluesys 자원을 건드리지 않는다: 모든 응답에 X-KETI-Mock 헤더가 있어야 하며, 없으면 값을 버리고
//     ErrNotMockServer 를 돌려준다. 힌트(POST)는 GET /info 사전 확인이 통과한 뒤에만 보낸다.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"ai-storage-orchestrator/pkg/storagebackend/gluesysmock"
)

// AdapterGluesysMock은 모의 API 어댑터 이름이다. 실제 "gluesys" 값은 규격 확정 전까지 예약(Select 에서 unknown).
const AdapterGluesysMock = "gluesys-mock"

// SourceMock은 모의 서버에서 온 값이다(실측 아님).
const SourceMock = "mock"

// QualityMock은 모의 서버가 준 값의 품질이다(measured 아님).
const QualityMock = "mock"

// StatusMock은 힌트가 KETI 모의 서버에만 전달됐음을 뜻한다(Gluesys 로 보내지 않음).
const StatusMock = "mock"

// 환경 변수.
const (
	EnvGluesysMockEndpoint = "GLUESYS_MOCK_ENDPOINT"            // 모의 서버 base URL(필수)
	EnvGluesysMockTimeout  = "GLUESYS_MOCK_TIMEOUT"             // 요청 제한(기본 5s)
	EnvMockAsMeasured      = "STORAGE_BACKEND_MOCK_AS_MEASURED" // 시험 전용: mock 을 실측처럼(기본 false)
)

// ErrNotMockServer는 응답에 모의 표시 헤더가 없을 때다(실제 Gluesys 등을 가리킨 것으로 보고 거부).
var ErrNotMockServer = errors.New("endpoint is not the KETI gluesys mock server (missing " + gluesysmock.HeaderMock + " header); refusing — real Gluesys API is unconfirmed")

const reasonGluesysMock = "gluesys-mock adapter: values come from the KETI mock server implementing a KETI assumption of the Gluesys API (assumed-api v0, pending Gluesys confirmation); source=mock, NOT measured"

// GluesysMock은 모의 API 어댑터다.
type GluesysMock struct {
	base   string
	client *http.Client

	mu          sync.Mutex
	preflighted bool
}

// NewGluesysMock은 endpoint(모의 서버 base URL)로 어댑터를 만든다. client nil = 5s 제한 기본 클라이언트.
func NewGluesysMock(endpoint string, client *http.Client) (*GluesysMock, error) {
	e := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if e == "" {
		return nil, fmt.Errorf("%s adapter needs %s (KETI mock server URL)", AdapterGluesysMock, EnvGluesysMockEndpoint)
	}
	u, err := url.Parse(e)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%s=%q: want http(s)://host[:port]", EnvGluesysMockEndpoint, endpoint)
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &GluesysMock{base: e + gluesysmock.Prefix, client: client}, nil
}

func (g *GluesysMock) Name() string { return AdapterGluesysMock }

func (g *GluesysMock) Capabilities() Capabilities {
	return Capabilities{Adapter: AdapterGluesysMock, Connected: false, TierRead: true, VolumeIO: true, Hints: true,
		Reason: reasonGluesysMock + " (endpoint " + strings.TrimSuffix(g.base, gluesysmock.Prefix) + ")"}
}

// do 는 요청을 보내고 모의 헤더를 확인한 뒤 out 으로 디코드한다.
func (g *GluesysMock) do(ctx context.Context, method, path string, body interface{}, out interface{}) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base+path, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return fmt.Errorf("gluesys-mock %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.Header.Get(gluesysmock.HeaderMock) != gluesysmock.HeaderValue {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return fmt.Errorf("gluesys-mock %s %s: %w", method, path, ErrNotMockServer)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var eb gluesysmock.ErrorBody
		_ = json.Unmarshal(raw, &eb)
		return fmt.Errorf("gluesys-mock %s %s: HTTP %d: %s", method, path, resp.StatusCode, eb.Error)
	}
	var env gluesysmock.Envelope
	if err := json.Unmarshal(raw, &env); err != nil || env.DataOrigin != gluesysmock.DataOrigin {
		return fmt.Errorf("gluesys-mock %s %s: %w (data_origin=%q)", method, path, ErrNotMockServer, env.DataOrigin)
	}
	return json.Unmarshal(raw, out)
}

// preflight 는 POST 전에 GET /info 로 모의 서버임을 확인한다(성공은 기억).
func (g *GluesysMock) preflight(ctx context.Context) error {
	g.mu.Lock()
	ok := g.preflighted
	g.mu.Unlock()
	if ok {
		return nil
	}
	var info gluesysmock.Info
	if err := g.do(ctx, http.MethodGet, "/info", nil, &info); err != nil {
		return err
	}
	if !info.Mock {
		return ErrNotMockServer
	}
	g.mu.Lock()
	g.preflighted = true
	g.mu.Unlock()
	return nil
}

func volPath(v Volume, what string) string {
	return "/volumes/" + url.PathEscape(v.Namespace) + "/" + url.PathEscape(v.PVC) + "/" + what
}

func (g *GluesysMock) TierOf(ctx context.Context, v Volume) (TierInfo, error) {
	var vt gluesysmock.VolumeTier
	if err := g.do(ctx, http.MethodGet, volPath(v, "tier"), nil, &vt); err != nil {
		return TierInfo{Volume: v, Source: SourceMock}, err
	}
	return TierInfo{Volume: v, Pool: vt.Pool, Tier: vt.Tier, Source: SourceMock, ObservedAt: vt.ObservedAt, Note: reasonGluesysMock}, nil
}

func (g *GluesysMock) VolumeIO(ctx context.Context, v Volume) (IOStats, error) {
	var vi gluesysmock.VolumeIO
	if err := g.do(ctx, http.MethodGet, volPath(v, "io"), nil, &vi); err != nil {
		return IOStats{Source: SourceMock}, err
	}
	return IOStats{ReadBytes: vi.ReadBytes, WriteBytes: vi.WriteBytes, ReadOps: vi.ReadOps, WriteOps: vi.WriteOps,
		WindowSeconds: vi.WindowSeconds, Source: SourceMock, ObservedAt: vi.ObservedAt, Note: reasonGluesysMock}, nil
}

func (g *GluesysMock) Hint(ctx context.Context, req HintRequest) (HintResult, error) {
	res := HintResult{Adapter: AdapterGluesysMock, Kind: req.Kind, Dataset: req.Dataset, At: time.Now()}
	if err := g.preflight(ctx); err != nil {
		res.Status, res.Reason = StatusError, err.Error()
		return res, err
	}
	body := gluesysmock.Hint{Kind: req.Kind, Workload: req.Workload, Dataset: req.Dataset, Namespace: req.Namespace, Node: req.Node,
		PVC: req.PVC, PV: req.PV, BytesRead: req.BytesRead, BytesWritten: req.BytesWritten, AccessPattern: req.AccessPattern, Note: req.Note}
	var ack gluesysmock.HintAck
	if err := g.do(ctx, http.MethodPost, "/hints", body, &ack); err != nil {
		res.Status, res.Reason = StatusError, err.Error()
		return res, err
	}
	res.Status = StatusMock
	res.Reason = "hint delivered to the KETI gluesys mock server only (id " + ack.ID + "), NOT to Gluesys"
	return res, nil
}

func mockQuality(present bool) string {
	if present {
		return QualityMock
	}
	return QualityMissing
}

func (g *GluesysMock) QueryNodeStorage(ctx context.Context, node string) (NodeStorage, error) {
	var ms gluesysmock.NodeStorage
	if err := g.do(ctx, http.MethodGet, "/nodes/"+url.PathEscape(node)+"/storage", nil, &ms); err != nil {
		return missingNodeStorage(node, SourceMock, reasonGluesysMock+"; query failed: "+err.Error()), err
	}
	out := NodeStorage{Node: node, StorageNodeID: ms.StorageNodeID, RackID: ms.RackID, Source: SourceMock,
		ObservedAt: ms.ObservedAt, Reason: reasonGluesysMock,
		Quality: NodeQuality{StorageNodeID: mockQuality(ms.StorageNodeID != ""), RackID: mockQuality(ms.RackID != "")}}
	if out.ObservedAt.IsZero() {
		out.ObservedAt = time.Now()
	}
	for _, t := range ms.Tiers {
		out.Tiers = append(out.Tiers, TierStorage{
			Tier: t.Tier, CapacityBytes: t.CapacityBytes, FreeBytes: t.FreeBytes, MaxIOPS: t.MaxIOPS,
			MaxThroughputBps: t.MaxThroughputBps, CacheHitRatio: t.CacheHitRatio, QueueDepth: t.QueueDepth, LatencyMs: t.LatencyMs,
			Quality: TierQuality{
				CapacityBytes: mockQuality(t.CapacityBytes != nil), FreeBytes: mockQuality(t.FreeBytes != nil),
				MaxIOPS: mockQuality(t.MaxIOPS != nil), MaxThroughputBps: mockQuality(t.MaxThroughputBps != nil),
				CacheHitRatio: mockQuality(t.CacheHitRatio != nil), QueueDepth: mockQuality(t.QueueDepth != nil),
				LatencyMs: mockQuality(t.LatencyMs != nil),
			},
		})
	}
	return out, nil
}

// MeasuredPolicy는 어떤 출처를 실측으로 칠지 정한다. 0 값(기본)은 source=backend 만 실측이다.
type MeasuredPolicy struct {
	// AllowMock은 시험 전용: source=mock 과 quality=mock 을 실측처럼 친다.
	AllowMock bool
}

// MeasuredPolicyFromEnv는 STORAGE_BACKEND_MOCK_AS_MEASURED=true 이고 STORAGE_BACKEND_ADAPTER=gluesys-mock 일 때만 AllowMock 이다.
func MeasuredPolicyFromEnv(env func(string) string) MeasuredPolicy {
	on := false
	switch strings.ToLower(strings.TrimSpace(env(EnvMockAsMeasured))) {
	case "true", "1", "yes", "on":
		on = true
	}
	return MeasuredPolicy{AllowMock: on && strings.EqualFold(strings.TrimSpace(env(EnvAdapter)), AdapterGluesysMock)}
}

// Counts는 source 가 이 정책에서 실측인지다.
func (p MeasuredPolicy) Counts(source string) bool {
	return IsMeasured(source) || (p.AllowMock && source == SourceMock)
}

func (p MeasuredPolicy) countsQuality(q string) bool {
	return q == QualityMeasured || (p.AllowMock && q == QualityMock)
}

// IsMeasuredUnder는 정책 p 에서 실측 필드가 하나라도 있는지다(IsMeasured = 기본 정책).
func (n NodeStorage) IsMeasuredUnder(p MeasuredPolicy) bool {
	if !p.Counts(n.Source) {
		return false
	}
	if p.countsQuality(n.Quality.StorageNodeID) || p.countsQuality(n.Quality.RackID) {
		return true
	}
	for _, t := range n.Tiers {
		q := t.Quality
		for _, v := range []string{q.CapacityBytes, q.FreeBytes, q.MaxIOPS, q.MaxThroughputBps, q.CacheHitRatio, q.QueueDepth, q.LatencyMs} {
			if p.countsQuality(v) {
				return true
			}
		}
	}
	return false
}

// TierAvailabilityUnder는 정책 p 의 TierAvailability 다.
func TierAvailabilityUnder(p MeasuredPolicy, info TierInfo, err error) Availability {
	if err != nil || !p.Counts(info.Source) {
		return unavailableBecause(info.Source, err)
	}
	if info.Pool == "" && info.Tier == "" {
		return Availability{Status: "unavailable", Reason: "storage backend returned no pool/tier"}
	}
	av := Availability{Available: true, Status: "available"}
	if info.Source == SourceMock {
		av.Reason = "TEST ONLY: mock counted as measured (" + EnvMockAsMeasured + "=true)"
	}
	return av
}

// IOAvailabilityUnder는 정책 p 의 IOAvailability 다.
func IOAvailabilityUnder(p MeasuredPolicy, io IOStats, err error) Availability {
	if err != nil || !p.Counts(io.Source) {
		return unavailableBecause(io.Source, err)
	}
	av := Availability{Available: true, Status: "available"}
	if io.Source == SourceMock {
		av.Reason = "TEST ONLY: mock counted as measured (" + EnvMockAsMeasured + "=true)"
	}
	return av
}
