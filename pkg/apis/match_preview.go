package apis

import (
	"context"
	"net/http"
	"strings"

	"ai-storage-orchestrator/pkg/types"
	"github.com/gin-gonic/gin"
)

// MatchPreviewFunc는 trace의 최신 스냅샷·P7 판정으로 후보 노드 P3 Match를 계산한다(실행·저장 없음).
type MatchPreviewFunc func(ctx context.Context, traceID string, candidates []string, requiredTier string) (*types.MatchResultV1, []string, error)

// SetMatchPreview는 P3 미리보기 계산기를 주입한다.
func (h *Handler) SetMatchPreview(f MatchPreviewFunc) { h.matchPreview = f }

// previewMatch: GET /api/v1/match/preview?trace_id=&candidates=a,b&required_tier= [P3]
func (h *Handler) previewMatch(c *gin.Context) {
	if h.matchPreview == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "match preview unavailable"})
		return
	}
	trace := c.Query("trace_id")
	var cands []string
	for _, n := range strings.Split(c.Query("candidates"), ",") {
		if n = strings.TrimSpace(n); n != "" {
			cands = append(cands, n)
		}
	}
	if trace == "" || len(cands) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "trace_id and candidates required"})
		return
	}
	res, lines, err := h.matchPreview(c.Request.Context(), trace, cands, c.Query("required_tier"))
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		return
	}
	for _, l := range lines {
		logP(trace, "P3", "preview %s", l)
	}
	c.JSON(http.StatusOK, gin.H{"match": res, "log": lines})
}
