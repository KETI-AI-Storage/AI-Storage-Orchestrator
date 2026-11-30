package apis

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// POST /api/v1/mount-probe: 정책 엔진이 목적지를 확정하기 전에 부른다.
func TestMountProbeEndpoint(t *testing.T) {
	h := NewHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil)

	// 주입 전에는 503(없는 기능을 성공으로 답하지 않는다).
	rec := httptest.NewRecorder()
	h.SetupRoutes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/mount-probe",
		strings.NewReader(`{"node":"gpu-node3","mount_key":"p-nfs"}`)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("주입 전 status %d: %s", rec.Code, rec.Body.String())
	}

	var gotNode, gotKey string
	h.SetMountProbe(func(_ context.Context, node, key string) (string, string, string, string) {
		gotNode, gotKey = node, key
		return "ok", "probe-pod", "stat 성공", "ai-storage-tier-nvme"
	})
	router := h.SetupRoutes()

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/mount-probe",
		strings.NewReader(`{"node":"gpu-node3","mount_key":"p-nfs"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("json: %v (%s)", err, rec.Body.String())
	}
	if out["result"] != "ok" || out["method"] != "probe-pod" || out["pvc"] != "ai-storage-tier-nvme" {
		t.Fatalf("응답이 다르다: %+v", out)
	}
	if gotNode != "gpu-node3" || gotKey != "p-nfs" {
		t.Fatalf("인자가 전달되지 않았다: node=%q key=%q", gotNode, gotKey)
	}

	for _, body := range []string{`{`, `{"node":"","mount_key":"p-nfs"}`, `{"node":"n"}`} {
		rec = httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/mount-probe", strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s → status %d (400 기대)", body, rec.Code)
		}
	}
}
