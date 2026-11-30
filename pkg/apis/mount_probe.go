package apis

import (
	"context"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// MountProbeFunc 는 목적지 후보 노드가 그 실증 키의 저장소를 마운트할 수 있는지 확인 파드 1회로 판정한다.
// 결과는 ok | fail | unknown 이고, 판정 뒤 확인 파드는 삭제되며 결과는 허브에 기록된다.
type MountProbeFunc func(ctx context.Context, node, mountKey string) (result, method, reason, pvc string)

// SetMountProbe 는 확인 파드 실행기를 주입한다(nil 이면 엔드포인트가 503).
func (h *Handler) SetMountProbe(f MountProbeFunc) { h.mountProbe = f }

// mountProbeRequest 는 POST /api/v1/mount-probe 본문이다.
type mountProbeRequest struct {
	Node     string `json:"node"`
	MountKey string `json:"mount_key"`
}

// probeMount: POST /api/v1/mount-probe — 정책 엔진이 목적지를 확정하기 전에 부른다.
//
// 이 엔드포인트는 노드에 아무것도 쓰지 않는다(라벨·annotation 없음). 확인 파드는
// 워크로드 네임스페이스의 Bound ReadWriteMany PVC 를 읽기 전용으로 마운트해 stat 만 하고 삭제된다.
func (h *Handler) probeMount(c *gin.Context) {
	if h.mountProbe == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "mount probe unavailable"})
		return
	}
	var req mountProbeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json payload"})
		return
	}
	req.Node = strings.TrimSpace(req.Node)
	req.MountKey = strings.TrimSpace(req.MountKey)
	if req.Node == "" || req.MountKey == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "node and mount_key required"})
		return
	}
	result, method, reason, pvc := h.mountProbe(c.Request.Context(), req.Node, req.MountKey)
	c.JSON(http.StatusOK, gin.H{
		"node": req.Node, "mount_key": req.MountKey,
		"result": result, "method": method, "reason": reason, "pvc": pvc,
	})
}
