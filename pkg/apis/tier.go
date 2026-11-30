package apis

import (
	"context"
	"errors"
	"net/http"

	"ai-storage-orchestrator/pkg/tier"
	"github.com/gin-gonic/gin"
)

// TierHistoryLister는 계층 이동 이력 조회다.
type TierHistoryLister interface {
	List(ctx context.Context, namespace, pvc string) ([]tier.MoveRecord, error)
}

// SetTierProvider는 티어 판정·지정 provider와 이력 저장소를 주입한다.
func (h *Handler) SetTierProvider(r tier.Reader, w tier.Writer, hist TierHistoryLister) {
	h.tierReader, h.tierWriter, h.tierHistory = r, w, hist
}

func (h *Handler) registerTierRoutes(v1 *gin.RouterGroup) {
	v1.GET("/tiers/pvc/:namespace/:name", h.resolveTier)
	v1.POST("/tiers/moves", h.moveTier)
	v1.GET("/tiers/moves", h.listTierMoves)
}

// resolveTier는 PVC→PV→(라벨/SC)→풀→티어 판정 결과를 반환한다.
func (h *Handler) resolveTier(c *gin.Context) {
	if h.tierReader == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "tier provider unavailable"})
		return
	}
	r, err := h.tierReader.ResolvePVC(c.Request.Context(), c.Param("namespace"), c.Param("name"))
	if errors.Is(err, tier.ErrLookupSpecUnspecified) {
		// 판정 보류: 조회 API 규격 미확정. 티어는 미확인으로 돌려준다.
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error(), "reading": r})
		return
	}
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, r)
}

type tierMoveBody struct {
	Namespace string `json:"namespace"`
	PVC       string `json:"pvc"`
	Target    string `json:"target"`
	Trigger   string `json:"trigger"`
	Execute   bool   `json:"execute"`
}

// moveTier는 티어 지정·이동이다. execute=true가 명시되지 않으면 dry-run이다.
func (h *Handler) moveTier(c *gin.Context) {
	if h.tierWriter == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "tier provider unavailable"})
		return
	}
	var b tierMoveBody
	if err := c.ShouldBindJSON(&b); err != nil || b.Namespace == "" || b.PVC == "" || b.Target == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "namespace, pvc, target required"})
		return
	}
	if b.Trigger == "" {
		b.Trigger = "api"
	}
	rec, err := h.tierWriter.Move(c.Request.Context(), tier.MoveRequest{Namespace: b.Namespace, PVC: b.PVC, Target: b.Target, Trigger: b.Trigger, Execute: b.Execute})
	if errors.Is(err, tier.ErrMoveDisabled) || errors.Is(err, tier.ErrMoveSpecUnspecified) || errors.Is(err, tier.ErrLookupSpecUnspecified) {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error(), "record": rec})
		return
	}
	if err != nil {
		c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error(), "record": rec})
		return
	}
	if rec.Status == tier.StatusFailed {
		// 실행 단계 실패(예: 비상 경로 lfs migrate 실패)는 오류 없이 레코드로만 돌아와도 성공 응답이 아니다.
		c.JSON(http.StatusBadGateway, gin.H{"error": rec.Error, "record": rec})
		return
	}
	c.JSON(http.StatusOK, rec)
}

func (h *Handler) listTierMoves(c *gin.Context) {
	if h.tierHistory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "tier history unavailable"})
		return
	}
	recs, err := h.tierHistory.List(c.Request.Context(), c.Query("namespace"), c.Query("pvc"))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"moves": recs})
}
