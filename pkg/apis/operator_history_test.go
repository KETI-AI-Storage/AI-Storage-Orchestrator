package apis

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"ai-storage-orchestrator/pkg/operatorhistory"
	"github.com/gin-gonic/gin"
)

// INT-06·OPS-07: 이미 기록되는 오퍼레이터 이력을 워크로드(namespace/name)로 조회한다. 읽기만 한다.
func TestOperatorHistoryByWorkload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	st, _ := operatorhistory.Open("")
	rolled := false
	st.Record(operatorhistory.Entry{WorkloadID: "w/train-0", Namespace: "w", Action: "migrate", Result: "success", Node: "gpu-node3",
		ExecutionCondition: "queue_contention 3/3", JudgmentBasis: "storage_wait_ratio 0.6>=0.2", RolledBack: &rolled})
	st.Record(operatorhistory.Entry{WorkloadID: "w/other", Namespace: "w", Action: "migrate", Result: "failed"})
	h := &Handler{operatorHistory: st}
	r := gin.New()
	r.GET("/api/v1/operator-history", h.getOperatorHistory)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/operator-history?namespace=w&name=train-0", nil))
	var got struct {
		WorkloadID string                  `json:"workload_id"`
		Count      int                     `json:"count"`
		Entries    []operatorhistory.Entry `json:"entries"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil {
		t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
	}
	if got.WorkloadID != "w/train-0" || got.Count != 1 || got.Entries[0].Node != "gpu-node3" || got.Entries[0].RolledBack == nil {
		t.Fatalf("got=%+v", got)
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/operator-history?namespace=w&name=none", nil))
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Count != 0 || got.Entries == nil {
		t.Fatalf("unknown workload must be 200 with empty entries: code=%d body=%s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/operator-history?namespace=w", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing name = %d", w.Code)
	}
}

func TestOperatorHistoryRouteRegistered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handler{}
	r := h.SetupRoutes()
	found := false
	for _, rt := range r.Routes() {
		if rt.Method == http.MethodGet && rt.Path == "/api/v1/operator-history" {
			found = true
		}
	}
	if !found {
		t.Fatal("GET /api/v1/operator-history not registered")
	}
}
