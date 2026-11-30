// Package apis는 Context HTTP API(PUT/GET, P2)를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-17
package apis

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/types"
	"github.com/gin-gonic/gin"
)

// TestContextPutThenGet은 PUT으로 생성한 Context를 GET으로 그대로 조회할 수 있는지 검증한다.
func TestContextPutThenGet(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, _ := controller.NewFileContextStore("") // 빈 경로 = 메모리
	h := &Handler{contextStore: store}
	r := gin.New()
	r.PUT("/api/v1/contexts/:context_id", h.putContext)
	r.GET("/api/v1/contexts/:context_id", h.getContext)

	// NOTE: FileContextStore.Put은 context_id/run_id/stage_id를 필수로 요구하므로
	// Scope.RunID/StageID를 반드시 채워야 한다(비우면 revision 검사 전에 400/500으로 실패).
	ready := true
	env := types.ContextEnvelopeV1{
		APIVersion:   "context.apollo.keti/v1",
		ContextID:    "ctx-1",
		Revision:     1,
		TraceID:      "trace-1",
		Scope:        types.ContextScope{Namespace: "default", RunID: "run-1", StageID: "stage-1"},
		StorageReady: &ready,
	}
	body, _ := json.Marshal(env)
	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPut, "/api/v1/contexts/ctx-1", bytes.NewReader(body))
	r.ServeHTTP(w, req)
	if w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("put code=%d body=%s", w.Code, w.Body.String())
	}

	w2 := httptest.NewRecorder()
	req2, _ := http.NewRequest(http.MethodGet, "/api/v1/contexts/ctx-1", nil)
	r.ServeHTTP(w2, req2)
	var got types.ContextEnvelopeV1
	if w2.Code != http.StatusOK || json.Unmarshal(w2.Body.Bytes(), &got) != nil || got.TraceID != "trace-1" {
		t.Fatalf("get code=%d got=%#v", w2.Code, got)
	}
}

// TestContextPutRevisionConflict은 stored revision 이하로 PUT하면 409가 되는지 검증한다.
//
// FileContextStore.Put의 실제 CAS 계약: expectedRevision은 "현재 저장된 revision"과
// 비교되고, 일치하면 store가 스스로 revision을 (actual+1)로 승격해 저장한다. 즉
// envelope.Revision 필드 자체는 저장되는 revision을 결정하지 않고, putContext가
// `expected := env.Revision - 1` 로 변환해 CAS 기대값(=클라이언트가 믿는 현재
// revision)으로만 사용한다. 그러므로 같은 Revision(1)으로 두 번 PUT하면:
//
//	1번째: expected=0, actual(store 비어있음)=0 → 일치 → 저장, 실제 revision=1
//	2번째: expected=0(env.Revision 그대로 1이므로), actual=1 → 불일치 → 409
//
// 가 되어 아래 테스트가 실제 store 구현과 그대로 맞아떨어진다.
func TestContextPutRevisionConflict(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, _ := controller.NewFileContextStore("")
	h := &Handler{contextStore: store}
	r := gin.New()
	r.PUT("/api/v1/contexts/:context_id", h.putContext)
	put := func(rev int64) int {
		env := types.ContextEnvelopeV1{
			APIVersion: "context.apollo.keti/v1",
			ContextID:  "ctx-1",
			Revision:   rev,
			TraceID:    "t",
			Scope:      types.ContextScope{Namespace: "default", RunID: "run-1", StageID: "stage-1"},
		}
		b, _ := json.Marshal(env)
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(http.MethodPut, "/api/v1/contexts/ctx-1", bytes.NewReader(b))
		r.ServeHTTP(w, req)
		return w.Code
	}
	if code := put(1); code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("first put want 200/201 got %d", code)
	}
	if code := put(1); code != http.StatusConflict { // 낮거나 같은 revision → 409
		t.Fatalf("want 409 got %d", code)
	}
}

// TestContextRoutesRegisterWithoutPanic은 기존 정적 라우트(POST /contexts/diagnosis)와
// 새 파라미터 라우트(PUT/GET /contexts/:context_id)가 gin 라우터 트리에서 충돌해
// panic을 일으키지 않는지 검증한다. gin은 HTTP 메서드별로 트리가 분리돼 있어
// POST(diagnosis, 정적)와 PUT/GET(:context_id, 파라미터)은 서로 다른 트리이므로
// 공존 가능해야 한다.
func TestContextRoutesRegisterWithoutPanic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("route setup panicked: %v", r)
		}
	}()
	h := &Handler{}
	_ = h.SetupRoutes()
}
