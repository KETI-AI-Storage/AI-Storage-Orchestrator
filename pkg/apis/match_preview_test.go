package apis

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"ai-storage-orchestrator/pkg/types"
	"github.com/gin-gonic/gin"
)

func TestMatchPreviewEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &Handler{}
	var gotCands []string
	h.SetMatchPreview(func(_ context.Context, trace string, c []string, req string) (*types.MatchResultV1, []string, error) {
		gotCands = c
		return &types.MatchResultV1{TraceID: trace, Profile: "default"}, []string{"match profile=default"}, nil
	})
	r := gin.New()
	r.GET("/api/v1/match/preview", h.previewMatch)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/match/preview?trace_id=tr&candidates=a,%20b", nil))
	if w.Code != 200 || len(gotCands) != 2 || gotCands[1] != "b" {
		t.Fatalf("code=%d cands=%v body=%s", w.Code, gotCands, w.Body.String())
	}
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/match/preview?trace_id=tr", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing candidates = %d", w.Code)
	}
}
