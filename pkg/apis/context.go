// Package apis: Context HTTP API (P2 생성/조회).
package apis

import (
	"net/http"
	"strconv"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/types"
	"github.com/gin-gonic/gin"
)

// putContext는 revision CAS로 Context를 생성/갱신한다. [P2]
//
// CAS 계약(controller.FileContextStore.Put 기준): expectedRevision은 "현재 저장된
// revision"과 비교된다(없으면 0). 클라이언트가 보내는 env.Revision은 "이번에
// 성립시키려는 revision"을 의미하므로, 기대하는 현재 revision은 그보다 1 작다.
// 즉 최초 생성 시 env.Revision=1 → expected=0 (store가 비어있을 때의 actual과 일치).
func (h *Handler) putContext(c *gin.Context) {
	if h.contextStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "context store unavailable"})
		return
	}
	var env types.ContextEnvelopeV1
	if err := c.ShouldBindJSON(&env); err != nil || env.ContextID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "context_id required"})
		return
	}
	env.ContextID = c.Param("context_id")
	expected := env.Revision - 1 // 새 revision이 기존+1이라는 계약: 기대 이전 revision을 CAS로 전달
	saved, err := h.contextStore.Put(c.Request.Context(), &env, expected)
	if err != nil {
		c.JSON(controller.ContextStoreHTTPStatus(err), gin.H{"error": err.Error()})
		return
	}
	ready := "unknown"
	if saved.StorageReady != nil {
		ready = strconv.FormatBool(*saved.StorageReady)
	}
	logP(saved.TraceID, "P2", "context stored id=%s revision=%d storage_ready=%s", saved.ContextID, saved.Revision, ready)
	// 최초 생성(revision=1)은 201, 그 외 갱신은 200으로 구분해 응답한다.
	status := http.StatusOK
	if saved.Revision == 1 {
		status = http.StatusCreated
	}
	c.JSON(status, saved)
}

// getContext는 context_id로 최신 Context를 반환한다. [P4]
func (h *Handler) getContext(c *gin.Context) {
	if h.contextStore == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "context store unavailable"})
		return
	}
	env, err := h.contextStore.Get(c.Request.Context(), c.Param("context_id"))
	if err != nil || env == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return
	}
	c.JSON(http.StatusOK, env)
}
