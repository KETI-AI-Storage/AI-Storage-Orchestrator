package apis

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
	"github.com/gin-gonic/gin"
)

// 저장 후 trace_id 최신 조회가 같은 스냅샷을 돌려주는지 검증한다.
func TestStorageSnapshotIngestAndLatestByTrace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := newFakeSnapshotRepo()
	h := &Handler{snapshotRepo: repo}
	r := gin.New()
	v1 := r.Group("/api/v1")
	v1.POST("/storage-snapshots", h.ingestStorageSnapshot)
	v1.GET("/storage-snapshots/latest", h.getLatestStorageSnapshotByTrace)

	snap := types.StorageSnapshotV1{
		APIVersion: types.StorageSnapshotAPIVersionV1, SnapshotID: "snap-1",
		TraceID: "trace-1", ContextID: "ctx-1", Pod: "oe2e-target", Node: "w1",
	}
	body, _ := json.Marshal(snap)
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/storage-snapshots", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("ingest code=%d body=%s", w.Code, w.Body.String())
	}

	w2 := httptest.NewRecorder()
	req2, _ := http.NewRequest(http.MethodGet, "/api/v1/storage-snapshots/latest?trace_id=trace-1", nil)
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("latest code=%d", w2.Code)
	}
	var got types.StorageSnapshotV1
	if err := json.Unmarshal(w2.Body.Bytes(), &got); err != nil || got.SnapshotID != "snap-1" {
		t.Fatalf("got=%#v err=%v", got, err)
	}
}

// trace_id 누락 저장은 400.
func TestStorageSnapshotIngestRejectsMissingTrace(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handler{snapshotRepo: newFakeSnapshotRepo()}
	r := gin.New()
	r.POST("/api/v1/storage-snapshots", h.ingestStorageSnapshot)
	body, _ := json.Marshal(types.StorageSnapshotV1{SnapshotID: "x"})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/storage-snapshots", bytes.NewReader(body))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 got %d", w.Code)
	}
}

type fakeSnapshotRepo struct {
	items map[string]*types.StorageSnapshotV1
}

func newFakeSnapshotRepo() *fakeSnapshotRepo {
	return &fakeSnapshotRepo{items: map[string]*types.StorageSnapshotV1{}}
}
func (f *fakeSnapshotRepo) Put(_ context.Context, s *types.StorageSnapshotV1) error {
	f.items[s.TraceID] = s
	return nil
}
func (f *fakeSnapshotRepo) Get(_ context.Context, ref string) (*types.StorageSnapshotV1, error) {
	return nil, nil
}
func (f *fakeSnapshotRepo) GetLatestByTrace(_ context.Context, trace string) (*types.StorageSnapshotV1, error) {
	if s, ok := f.items[trace]; ok {
		return s, nil
	}
	return nil, nil
}

type fakeEnricher struct{ called int }

func (f *fakeEnricher) Enrich(_ context.Context, s *types.StorageSnapshotV1) {
	f.called++
	v := 3.0
	s.Metrics.ConcurrentJobCount = &types.MetricSample{Value: &v, Availability: "available", Quality: "measured", Source: "fake", Scope: "node"}
}

// 인제스트 시 보강기가 저장 전에 호출되어 결과가 저장되는지 검증한다.
func TestStorageSnapshotIngestEnrichesBeforeStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	repo := newFakeSnapshotRepo()
	enr := &fakeEnricher{}
	h := &Handler{snapshotRepo: repo}
	h.SetSnapshotEnricher(enr)
	r := gin.New()
	r.POST("/api/v1/storage-snapshots", h.ingestStorageSnapshot)
	body, _ := json.Marshal(types.StorageSnapshotV1{SnapshotID: "s", TraceID: "tr", Pod: "ns/p"})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/storage-snapshots", bytes.NewReader(body))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated || enr.called != 1 {
		t.Fatalf("code=%d called=%d", w.Code, enr.called)
	}
	if got := repo.items["tr"]; got.Metrics.ConcurrentJobCount == nil || *got.Metrics.ConcurrentJobCount.Value != 3 {
		t.Fatalf("stored snapshot not enriched: %+v", got.Metrics.ConcurrentJobCount)
	}
}

// listingSnapshotRepo 는 ListByTrace 를 지원하는 가짜 저장소다.
type listingSnapshotRepo struct {
	*fakeSnapshotRepo
	all []*types.StorageSnapshotV1
}

func (l *listingSnapshotRepo) ListByTrace(_ context.Context, trace string) ([]*types.StorageSnapshotV1, error) {
	var out []*types.StorageSnapshotV1
	for _, s := range l.all {
		if s.TraceID == trace {
			out = append(out, s)
		}
	}
	return out, nil
}

// v2.13 item 7: GET /storage-snapshots?trace_id=&pod= 는 그 파드의 스냅샷을 수집 시각 오름차순으로(마지막 limit 개) 돌려준다
// (caching 측정 트리거가 연속 구간의 읽기 처리율을 본다).
func TestStorageSnapshotListByTraceAndPod(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t0 := time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC)
	repo := &listingSnapshotRepo{fakeSnapshotRepo: newFakeSnapshotRepo(), all: []*types.StorageSnapshotV1{
		{SnapshotID: "c", TraceID: "tr", Pod: "wl/a", CollectedAt: t0.Add(2 * time.Minute)},
		{SnapshotID: "a", TraceID: "tr", Pod: "wl/a", CollectedAt: t0},
		{SnapshotID: "b", TraceID: "tr", Pod: "wl/a", CollectedAt: t0.Add(time.Minute)},
		{SnapshotID: "x", TraceID: "tr", Pod: "wl/other", CollectedAt: t0.Add(3 * time.Minute)},
		{SnapshotID: "y", TraceID: "other", Pod: "wl/a", CollectedAt: t0.Add(4 * time.Minute)},
	}}
	h := &Handler{snapshotRepo: repo}
	r := gin.New()
	r.GET("/api/v1/storage-snapshots", h.listStorageSnapshots)
	get := func(q string) (int, map[string]interface{}) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodGet, "/api/v1/storage-snapshots"+q, nil)
		r.ServeHTTP(w, req)
		var body map[string]interface{}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}
	code, body := get("?trace_id=tr&pod=wl/a&limit=2")
	if code != http.StatusOK {
		t.Fatalf("code %d %v", code, body)
	}
	snaps, _ := body["snapshots"].([]interface{})
	if len(snaps) != 2 || snaps[0].(map[string]interface{})["snapshot_id"] != "b" || snaps[1].(map[string]interface{})["snapshot_id"] != "c" {
		t.Fatalf("snapshots %v", snaps)
	}
	if code, _ := get("?pod=wl/a"); code != http.StatusBadRequest {
		t.Fatalf("missing trace code %d", code)
	}
	h2 := &Handler{snapshotRepo: newFakeSnapshotRepo()}
	r2 := gin.New()
	r2.GET("/api/v1/storage-snapshots", h2.listStorageSnapshots)
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/api/v1/storage-snapshots?trace_id=tr", nil)
	r2.ServeHTTP(w, req)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("non-listing repo code %d", w.Code)
	}
}
