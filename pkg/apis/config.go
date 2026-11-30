package apis

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"ai-storage-orchestrator/pkg/configapi"

	"github.com/gin-gonic/gin"
)

// SetConfigService 는 설정 조회·검증·변경 서비스를 주입한다(nil 이면 /api/v1/config 경로가 503).
func (h *Handler) SetConfigService(s *configapi.Service) { h.configService = s }

// ConfigHistoryFunc 는 변경 이력을 허브에서 읽어 JSON 그대로 돌려준다.
type ConfigHistoryFunc func(ctx context.Context, query string) ([]byte, error)

// SetConfigHistory 는 이력 조회를 주입한다(nil 이면 /api/v1/config-changes 가 503).
func (h *Handler) SetConfigHistory(f ConfigHistoryFunc) { h.configHistory = f }

// getConfigChanges: GET /api/v1/config-changes — 허브의 변경 이력을 그대로 돌려준다(필터는 질의 문자열 그대로 전달).
func (h *Handler) getConfigChanges(c *gin.Context) {
	if h.configHistory == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "config change history unavailable"})
		return
	}
	if _, ok := h.authorizeConfig(c, configapi.VerbGet); !ok {
		return
	}
	body, err := h.configHistory(c.Request.Context(), c.Request.URL.RawQuery)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
		return
	}
	c.Data(http.StatusOK, "application/json", body)
}

// SetConfigAuthorizer 는 인증·인가를 주입한다. 주입되면 /api/v1/config 경로는 토큰을 요구한다.
// nil 이면 인가를 하지 않는다 — 클러스터 안에서는 main 이 항상 주입한다(클라이언트가 있을 때).
func (h *Handler) SetConfigAuthorizer(a configapi.Authorizer) { h.configAuthorizer = a }

// bearerToken 은 Authorization: Bearer <token> 을 꺼낸다.
func bearerToken(c *gin.Context) string {
	h := c.GetHeader("Authorization")
	const pfx = "Bearer "
	if len(h) > len(pfx) && strings.EqualFold(h[:len(pfx)], pfx) {
		return strings.TrimSpace(h[len(pfx):])
	}
	return ""
}

// authorizeConfig 는 verb 권한을 확인하고 이력에 남길 actor 를 돌려준다.
// 인가기가 없으면("" , true) 로 통과한다(클러스터 밖 단위 시험·클라이언트 없는 기동).
func (h *Handler) authorizeConfig(c *gin.Context, verb string) (string, bool) {
	if h.configAuthorizer == nil {
		return "", true
	}
	actor, err := h.configAuthorizer.Authorize(c.Request.Context(), bearerToken(c), verb)
	switch {
	case err == nil:
		return actor, true
	case errors.Is(err, configapi.ErrNoToken), errors.Is(err, configapi.ErrUnauthenticated):
		c.JSON(http.StatusUnauthorized, gin.H{"error": err.Error()})
	case errors.Is(err, configapi.ErrForbidden):
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error(), "actor": actor})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
	}
	return actor, false
}

// maxConfigBody 는 본문 상한이다(설정 파일은 수십 KB 규모).
const maxConfigBody = 1 << 20

// listConfig: GET /api/v1/config — 리소스 5종의 현재 상태(본문 제외).
func (h *Handler) listConfig(c *gin.Context) {
	if h.configService == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "config service unavailable"})
		return
	}
	if _, ok := h.authorizeConfig(c, configapi.VerbGet); !ok {
		return
	}
	c.JSON(http.StatusOK, gin.H{"resources": h.configService.List(c.Request.Context())})
}

// getConfig: GET /api/v1/config/:resource — 본문·sha256·etag 포함. 변경 시 If-Match 에 그 etag 를 쓴다.
func (h *Handler) getConfig(c *gin.Context) {
	if h.configService == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "config service unavailable"})
		return
	}
	if _, ok := h.authorizeConfig(c, configapi.VerbGet); !ok {
		return
	}
	snap, err := h.configService.Get(c.Request.Context(), c.Param("resource"))
	if errors.Is(err, configapi.ErrUnknownResource) {
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown config resource"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	if snap.ETag != "" {
		c.Header("ETag", snap.ETag)
	}
	c.JSON(http.StatusOK, snap)
}

// validateConfig: POST /api/v1/config/:resource/validate — 검사만 하고 아무것도 쓰지 않는다.
// 읽기 전용(보호) 리소스는 403 이다.
func (h *Handler) validateConfig(c *gin.Context) {
	if h.configService == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "config service unavailable"})
		return
	}
	// 검증은 아무것도 쓰지 않으므로 조회 권한으로 할 수 있다.
	if _, ok := h.authorizeConfig(c, configapi.VerbGet); !ok {
		return
	}
	name := c.Param("resource")
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxConfigBody))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cannot read body"})
		return
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "empty body"})
		return
	}
	err = h.configService.Validate(name, body)
	switch {
	case errors.Is(err, configapi.ErrUnknownResource):
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown config resource"})
	case errors.Is(err, configapi.ErrReadOnly):
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
	case err != nil:
		c.JSON(http.StatusBadRequest, gin.H{"valid": false, "error": err.Error()})
	default:
		c.JSON(http.StatusOK, gin.H{"valid": true, "resource": name})
	}
}

// putConfig: PUT /api/v1/config/:resource — 변경. If-Match 에 조회 때 받은 etag 를 넣는다.
//
// 막히는 경우: 권한 없음·쓰기 스위치 꺼짐·읽기 전용 리소스(403), etag 불일치(409),
// 검증 실패(400), 이력을 남길 수 없음(503). 어느 경우에도 저장소는 그대로다.
func (h *Handler) putConfig(c *gin.Context) {
	if h.configService == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "config service unavailable"})
		return
	}
	actor, ok := h.authorizeConfig(c, configapi.VerbUpdate)
	if !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxConfigBody))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cannot read body"})
		return
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "empty body"})
		return
	}
	if actor == "" {
		actor = "unauthenticated(local)"
	}
	res, err := h.configService.Put(c.Request.Context(), configapi.PutRequest{
		Resource: c.Param("resource"), Body: body,
		IfMatch: strings.Trim(strings.TrimSpace(c.GetHeader("If-Match")), `"`),
		Actor:   actor, TraceID: c.GetHeader("X-Trace-Id"),
	})
	switch {
	case err == nil:
		c.JSON(http.StatusOK, res)
	case errors.Is(err, configapi.ErrUnknownResource):
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown config resource"})
	case errors.Is(err, configapi.ErrReadOnly), errors.Is(err, configapi.ErrWriteDisabled), errors.Is(err, configapi.ErrProtectedKey):
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
	case errors.Is(err, configapi.ErrConflict):
		c.JSON(http.StatusConflict, gin.H{"error": err.Error(), "current_sha256": res.FromSHA256})
	case errors.Is(err, configapi.ErrHistoryUnavailable), errors.Is(err, configapi.ErrNotStored):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
	default:
		c.JSON(http.StatusBadRequest, gin.H{"applied": false, "error": err.Error()})
	}
}
