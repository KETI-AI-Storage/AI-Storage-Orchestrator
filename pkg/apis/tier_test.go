package apis

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"ai-storage-orchestrator/pkg/tier"
	"github.com/gin-gonic/gin"
)

type fakeTier struct{ lastReq tier.MoveRequest }

func (f *fakeTier) ResolvePVC(_ context.Context, ns, pvc string) (tier.Reading, error) {
	return tier.Reading{Namespace: ns, PVC: pvc, Tier: tier.Tier1, Pool: "nvmepool", Source: tier.SourceSynthetic}, nil
}
func (f *fakeTier) Move(_ context.Context, req tier.MoveRequest) (tier.MoveRecord, error) {
	f.lastReq = req
	st := tier.StatusDryRun
	if req.Execute {
		st = tier.StatusCompleted
	}
	return tier.MoveRecord{PVC: req.PVC, Status: st}, nil
}

func tierRouter(f *fakeTier) *gin.Engine {
	gin.SetMode(gin.TestMode)
	h := &Handler{}
	h.SetTierProvider(f, f, nil)
	r := gin.New()
	h.registerTierRoutes(r.Group("/api/v1"))
	return r
}

func TestTierResolveEndpoint(t *testing.T) {
	r := tierRouter(&fakeTier{})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/tiers/pvc/ns1/data", nil))
	var got tier.Reading
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Tier != tier.Tier1 || got.PVC != "data" {
		t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
	}
}

func TestTierMoveDefaultsToDryRun(t *testing.T) {
	f := &fakeTier{}
	r := tierRouter(f)
	body, _ := json.Marshal(map[string]interface{}{"namespace": "ns1", "pvc": "data", "target": "HDD"})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/tiers/moves", bytes.NewReader(body)))
	if w.Code != 200 || f.lastReq.Execute {
		t.Fatalf("code=%d execute=%v", w.Code, f.lastReq.Execute)
	}
	body, _ = json.Marshal(map[string]interface{}{"namespace": "ns1", "pvc": "data", "target": "HDD", "execute": true})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/tiers/moves", bytes.NewReader(body)))
	if !f.lastReq.Execute {
		t.Fatal("explicit execute flag must be honored")
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/tiers/moves", bytes.NewReader([]byte(`{"pvc":"x"}`))))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing fields = %d", w.Code)
	}
}

type heldTier struct{ fakeTier }

func (heldTier) ResolvePVC(_ context.Context, ns, pvc string) (tier.Reading, error) {
	return tier.Reading{Namespace: ns, PVC: pvc, Tier: tier.Unknown, Source: tier.SourceGluesys, Reason: "티어 미확인(판정 보류)"}, tier.ErrLookupSpecUnspecified
}
func (heldTier) Move(_ context.Context, req tier.MoveRequest) (tier.MoveRecord, error) {
	return tier.MoveRecord{PVC: req.PVC, Status: tier.StatusRejected, Error: "티어 이동 요청 비활성(tier.mover=disabled)"}, tier.ErrMoveDisabled
}

// TestTierEndpointsHeldAndDisabled는 조회 API 규격 미확정·이동 요청 비활성이 503과 사유로 응답하는지 검증한다.
func TestTierEndpointsHeldAndDisabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handler{}
	ht := heldTier{}
	h.SetTierProvider(ht, ht, nil)
	r := gin.New()
	h.registerTierRoutes(r.Group("/api/v1"))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/tiers/pvc/ns1/data", nil))
	if w.Code != http.StatusServiceUnavailable || !bytes.Contains(w.Body.Bytes(), []byte("조회 API 규격 미확정")) || !bytes.Contains(w.Body.Bytes(), []byte("unknown")) {
		t.Fatalf("resolve held: code=%d body=%s", w.Code, w.Body.String())
	}
	body, _ := json.Marshal(map[string]interface{}{"namespace": "ns1", "pvc": "data", "target": "HDD"})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/tiers/moves", bytes.NewReader(body)))
	if w.Code != http.StatusServiceUnavailable || !bytes.Contains(w.Body.Bytes(), []byte("tier.mover=disabled")) {
		t.Fatalf("move disabled: code=%d body=%s", w.Code, w.Body.String())
	}
}

type failedMoveTier struct{ fakeTier }

func (failedMoveTier) ResolvePVC(_ context.Context, ns, pvc string) (tier.Reading, error) {
	return tier.Reading{Namespace: ns, PVC: pvc}, nil
}

func (failedMoveTier) Move(_ context.Context, req tier.MoveRequest) (tier.MoveRecord, error) {
	return tier.MoveRecord{PVC: req.PVC, Status: tier.StatusFailed, Error: "호스트 lfs 실행 실패"}, nil
}

// TestTierMoveFailedRecordNot200은 이동 레코드가 failed면 오류 없이 반환돼도 200이 아니라 502로 응답하는지 검증한다.
func TestTierMoveFailedRecordNot200(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handler{}
	ft := failedMoveTier{}
	h.SetTierProvider(ft, ft, nil)
	r := gin.New()
	h.registerTierRoutes(r.Group("/api/v1"))
	body, _ := json.Marshal(map[string]interface{}{"namespace": "ns1", "pvc": "data", "target": "HDD", "execute": true})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/tiers/moves", bytes.NewReader(body)))
	if w.Code != http.StatusBadGateway || !bytes.Contains(w.Body.Bytes(), []byte("호스트 lfs 실행 실패")) {
		t.Fatalf("failed move: code=%d body=%s", w.Code, w.Body.String())
	}
}
