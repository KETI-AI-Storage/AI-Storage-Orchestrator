package apis

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/types"
	"github.com/gin-gonic/gin"
)

func TestDiagnoseInefficiencyEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rules, err := metrics.LoadInefficiencyRules(filepath.Join("..", "..", "configs", "inefficiency-rules-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	repo := newFakeSnapshotRepo()
	repo.items["tr"] = &types.StorageSnapshotV1{SnapshotID: "s", TraceID: "tr", Pod: "ns/p", Node: "n"}
	h := &Handler{snapshotRepo: repo}
	h.SetInefficiencyRules(&rules)
	r := gin.New()
	r.GET("/api/v1/diagnosis/inefficiency", h.diagnoseInefficiency)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/diagnosis/inefficiency?trace_id=tr", nil))
	var rep types.InefficiencyReport
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rep) != nil || len(rep.Causes) != 4 {
		t.Fatalf("code=%d body=%s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/diagnosis/inefficiency?trace_id=none", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown trace = %d", w.Code)
	}
}
