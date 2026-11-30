package apis

import (
	"context"
	"net/http"
	"strings"

	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/types"
	"github.com/gin-gonic/gin"
)

// SnapshotHistory는 trace의 스냅샷 목록 조회다(ConfigMapSnapshotRepository.ListByTrace).
type SnapshotHistory interface {
	ListByTrace(ctx context.Context, traceID string) ([]*types.StorageSnapshotV1, error)
}

// SetInefficiencyRules는 4대 원인 판정 규칙을 주입한다.
func (h *Handler) SetInefficiencyRules(r *metrics.InefficiencyRules) {
	h.inefficiencyRules = r
}

// diagnoseInefficiency는 trace의 최신 스냅샷과 이력으로 4대 원인을 원인별로 판정한다. [P7]
func (h *Handler) diagnoseInefficiency(c *gin.Context) {
	if h.snapshotRepo == nil || h.inefficiencyRules == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "snapshot repo or inefficiency rules unavailable"})
		return
	}
	trace := c.Query("trace_id")
	if trace == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "trace_id required"})
		return
	}
	snap, err := h.snapshotRepo.GetLatestByTrace(c.Request.Context(), trace)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if snap == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "no snapshot for trace"})
		return
	}
	var hist []*types.StorageSnapshotV1
	if hr, ok := h.snapshotRepo.(SnapshotHistory); ok {
		hist, _ = hr.ListByTrace(c.Request.Context(), trace)
	}
	// 설정 API 로 규칙이 바뀌면 재시작 없이 그 값을 쓴다(없으면 기동 시 값).
	rules := h.inefficiencyRules
	if live := metrics.Live(); live != nil {
		rules = live
	}
	rep := metrics.DiagnoseInefficiency(metrics.InefficiencyInput{Snapshot: snap, History: hist, CandidateNode: c.Query("candidate_node")}, *rules)
	for _, j := range rep.Causes {
		logP(trace, "P7", "cause=%s verdict=%s missing=%s reason=%s", j.Cause, j.Verdict, strings.Join(j.MissingInputs, ","), j.Reason)
	}
	c.JSON(http.StatusOK, rep)
}
