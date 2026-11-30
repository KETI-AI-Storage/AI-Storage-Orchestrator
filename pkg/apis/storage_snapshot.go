// Package apis: StorageSnapshot 인제스트/조회 핸들러 (P1/P7 수신).
package apis

import (
	"context"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"ai-storage-orchestrator/pkg/types"
	"github.com/gin-gonic/gin"
)

// SnapshotRepository는 StorageSnapshot 저장/조회와 trace_id 최신 조회를 제공한다.
type SnapshotRepository interface {
	Put(ctx context.Context, snapshot *types.StorageSnapshotV1) error
	Get(ctx context.Context, reference string) (*types.StorageSnapshotV1, error)
	GetLatestByTrace(ctx context.Context, traceID string) (*types.StorageSnapshotV1, error)
}

// SnapshotEnricher는 인제스트 시 K8s API로 연결 정보·클러스터 지표를 보강한다(pkg/enrich).
type SnapshotEnricher interface {
	Enrich(ctx context.Context, snapshot *types.StorageSnapshotV1)
}

// SetSnapshotEnricher는 스냅샷 보강기를 주입한다(nil이면 보강 없이 저장).
func (h *Handler) SetSnapshotEnricher(e SnapshotEnricher) {
	h.snapshotEnricher = e
}

// ingestStorageSnapshot은 io-observer 사이드카가 보낸 실측 스냅샷을 보강 후 저장한다. [P1][P7]
func (h *Handler) ingestStorageSnapshot(c *gin.Context) {
	if h.snapshotRepo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "snapshot repo unavailable"})
		return
	}
	var snap types.StorageSnapshotV1
	if err := c.ShouldBindJSON(&snap); err != nil || snap.TraceID == "" || snap.SnapshotID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "trace_id and snapshot_id required"})
		return
	}
	if snap.APIVersion == "" {
		snap.APIVersion = types.StorageSnapshotAPIVersionV1
	}
	if h.snapshotEnricher != nil {
		h.snapshotEnricher.Enrich(c.Request.Context(), &snap)
	}
	if err := h.snapshotRepo.Put(c.Request.Context(), &snap); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.Header("X-Trace-Id", snap.TraceID)
	// 단계별 실행 로그 (trace_id 기준 수집 대상)
	logP(snap.TraceID, "P1", "storage snapshot stored id=%s pod=%s node=%s pvc=%s status=%s window=%.0fs", snap.SnapshotID, snap.Pod, snap.Node, snap.PVC, snap.CollectionStatus, snap.WindowSeconds)
	logP(snap.TraceID, "P7", "diagnostic metrics received (8-series) source=local")
	c.JSON(http.StatusCreated, snap)
}

// getLatestStorageSnapshotByTrace는 trace_id로 최신 스냅샷을 반환한다.
func (h *Handler) getLatestStorageSnapshotByTrace(c *gin.Context) {
	if h.snapshotRepo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "snapshot repo unavailable"})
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
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	c.JSON(http.StatusOK, snap)
}

// SnapshotLister 는 trace_id 의 스냅샷 전체를 돌려주는 저장소다(ConfigMapSnapshotRepository.ListByTrace).
type SnapshotLister interface {
	ListByTrace(ctx context.Context, traceID string) ([]*types.StorageSnapshotV1, error)
}

// listStorageSnapshots 는 GET /api/v1/storage-snapshots?trace_id=<t>[&pod=<ns/name>][&limit=N] — trace(+파드)의 스냅샷을
// collected_at 오름차순으로, 마지막 limit 개(기본 20, 최대 200) 돌려준다. v2.13 item 7: caching 측정 트리거가 파드의
// 연속 구간 읽기 처리율을 읽는다.
func (h *Handler) listStorageSnapshots(c *gin.Context) {
	if h.snapshotRepo == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "snapshot repo unavailable"})
		return
	}
	lister, ok := h.snapshotRepo.(SnapshotLister)
	if !ok {
		c.JSON(http.StatusNotImplemented, gin.H{"error": "snapshot repo cannot list by trace"})
		return
	}
	trace := strings.TrimSpace(c.Query("trace_id"))
	if trace == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "trace_id required"})
		return
	}
	pod := strings.TrimSpace(c.Query("pod"))
	limit := 20
	if v, err := strconv.Atoi(c.Query("limit")); err == nil && v > 0 {
		limit = v
	}
	if limit > 200 {
		limit = 200
	}
	all, err := lister.ListByTrace(c.Request.Context(), trace)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	out := make([]*types.StorageSnapshotV1, 0, len(all))
	for _, s := range all {
		if s != nil && (pod == "" || s.Pod == pod) {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CollectedAt.Before(out[j].CollectedAt) })
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	c.JSON(http.StatusOK, gin.H{"trace_id": trace, "pod": pod, "count": len(out), "snapshots": out})
}

// logP는 trace_id + P단계 태그가 붙은 표준 실행 로그를 남긴다.
func logP(trace, stage, format string, args ...interface{}) {
	log.Printf("trace_id=%s [%s] "+format, append([]interface{}{trace, stage}, args...)...)
}
