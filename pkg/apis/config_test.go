package apis

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ai-storage-orchestrator/pkg/configapi"
)

type fileOnlyBackend struct{}

func (fileOnlyBackend) ReadFile(path string) ([]byte, error) { return os.ReadFile(path) }
func (fileOnlyBackend) ReadConfigMap(context.Context, string, string) (map[string]string, bool, error) {
	return nil, false, nil
}
func (fileOnlyBackend) ReadCR(context.Context, string, string) ([]byte, bool, error) {
	return nil, false, nil
}

const rulesYAML = `version: inefficiency-rules-api-test
locality: {rw_amplification_min: 1.5, remote_read_ratio_min: 0.5}
tier: {random_read_ratio_min: 0.7, small_file_ratio_min: 0.5, fsync_latency_ms_min: 5, throughput_utilization_min: 0.7, avg_io_latency_ms_min: 5, cache_hit_ratio_max: 0.5}
stage: {stage_transfer_bytes_min: 1024, temp_space_ratio_min: 0.2, metadata_ops_min: 10}
contention: {storage_wait_ratio_min: 0.2, node_util_ratio_min: 0.8, node_queue_depth_min: 2, concurrent_job_count_min: 2, fsync_latency_ms_min: 5}
`

func configHandler(t *testing.T) (*Handler, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "inefficiency-rules-v1.yaml")
	if err := os.WriteFile(path, []byte(rulesYAML), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	h := NewHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h.SetConfigService(configapi.NewService(fileOnlyBackend{}, func(k string) string {
		if k == "INEFFICIENCY_RULES_PATH" {
			return path
		}
		return ""
	}))
	return h, path
}

// 설정 서비스가 주입되지 않으면 503 이다(없는 기능을 성공으로 답하지 않는다).
func TestConfigEndpointsUnavailableWithoutService(t *testing.T) {
	h := NewHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router := h.SetupRoutes()
	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/api/v1/config", nil),
		httptest.NewRequest(http.MethodGet, "/api/v1/config/inefficiency-rules", nil),
		httptest.NewRequest(http.MethodPost, "/api/v1/config/inefficiency-rules/validate", strings.NewReader("x")),
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s %s → %d (503 기대)", req.Method, req.URL.Path, rec.Code)
		}
	}
}

// 목록은 5종을 본문 없이, 상세는 본문·sha256·etag 와 함께 돌려준다.
func TestConfigListAndGet(t *testing.T) {
	h, _ := configHandler(t)
	router := h.SetupRoutes()

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status %d: %s", rec.Code, rec.Body.String())
	}
	var list struct {
		Resources []configapi.Snapshot `json:"resources"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("json: %v (%s)", err, rec.Body.String())
	}
	if len(list.Resources) != 5 {
		t.Fatalf("5종 기대, %d종", len(list.Resources))
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/config/inefficiency-rules", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("get status %d: %s", rec.Code, rec.Body.String())
	}
	var snap configapi.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("json: %v", err)
	}
	if snap.Version != "inefficiency-rules-api-test" || snap.Body != rulesYAML || snap.SHA256 == "" {
		t.Fatalf("상세가 비었다: %+v", snap)
	}
	if rec.Header().Get("ETag") != snap.SHA256 {
		t.Fatalf("ETag 헤더=%q sha=%q", rec.Header().Get("ETag"), snap.SHA256)
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/config/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("모르는 리소스 status %d (404 기대)", rec.Code)
	}
}

// 검증은 쓰지 않는다. 통과 200, 실패 400, 읽기 전용 403.
func TestConfigValidate(t *testing.T) {
	h, path := configHandler(t)
	router := h.SetupRoutes()

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/config/inefficiency-rules/validate",
		strings.NewReader(strings.Replace(rulesYAML, "node_queue_depth_min: 2", "node_queue_depth_min: 3", 1))))
	if rec.Code != http.StatusOK {
		t.Fatalf("정상 본문 status %d: %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/config/inefficiency-rules/validate",
		strings.NewReader("version: x")))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("잘못된 본문 status %d (400 기대)", rec.Code)
	}

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/config/plugin-weights/validate",
		strings.NewReader(`{"plugins":{}}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("가중치 status %d (403 기대): %s", rec.Code, rec.Body.String())
	}

	// 검증이 파일을 건드리지 않았는지.
	b, err := os.ReadFile(path)
	if err != nil || string(b) != rulesYAML {
		t.Fatalf("검증이 파일을 바꿨다: err %v", err)
	}
}

// stubAuthorizer 는 토큰별 허용 verb 를 흉내낸다.
type stubAuthorizer struct {
	actor string
	allow map[string]bool
	calls []string
}

func (s *stubAuthorizer) Authorize(_ context.Context, token, verb string) (string, error) {
	s.calls = append(s.calls, token+":"+verb)
	if strings.TrimSpace(token) == "" {
		return "", configapi.ErrNoToken
	}
	if token == "junk" {
		return "", configapi.ErrUnauthenticated
	}
	if !s.allow[verb] {
		return s.actor, configapi.ErrForbidden
	}
	return s.actor, nil
}

// 인가가 붙으면 토큰 없는 조회는 401, 권한 없는 조회는 403 이다.
func TestConfigAuthEnforced(t *testing.T) {
	h, _ := configHandler(t)
	auth := &stubAuthorizer{actor: "system:serviceaccount:keti:cfg-viewer", allow: map[string]bool{"get": true}}
	h.SetConfigAuthorizer(auth)
	router := h.SetupRoutes()

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/config", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("토큰 없음 status %d (401 기대): %s", rec.Code, rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/config", nil)
	req.Header.Set("Authorization", "Bearer junk")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("잘못된 토큰 status %d (401 기대)", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/config/inefficiency-rules", nil)
	req.Header.Set("Authorization", "Bearer viewer-token")
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("조회 권한이 있으면 200 이어야 한다: %d %s", rec.Code, rec.Body.String())
	}

	// 권한 없는 계정의 조회는 403.
	none := &stubAuthorizer{actor: "system:serviceaccount:keti:nobody", allow: map[string]bool{}}
	h.SetConfigAuthorizer(none)
	req = httptest.NewRequest(http.MethodGet, "/api/v1/config", nil)
	req.Header.Set("Authorization", "Bearer some-token")
	rec = httptest.NewRecorder()
	h.SetupRoutes().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("권한 없음 status %d (403 기대)", rec.Code)
	}
}

// 검증(dry-run)은 조회 권한으로 할 수 있다 — 쓰지 않으니까.
func TestConfigValidateNeedsOnlyGet(t *testing.T) {
	h, _ := configHandler(t)
	auth := &stubAuthorizer{actor: "viewer", allow: map[string]bool{"get": true}}
	h.SetConfigAuthorizer(auth)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/config/inefficiency-rules/validate", strings.NewReader(rulesYAML))
	req.Header.Set("Authorization", "Bearer viewer-token")
	rec := httptest.NewRecorder()
	h.SetupRoutes().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("검증 status %d: %s", rec.Code, rec.Body.String())
	}
	if len(auth.calls) == 0 || !strings.HasSuffix(auth.calls[0], ":get") {
		t.Fatalf("검증은 get 권한을 봐야 한다: %v", auth.calls)
	}
}

// PUT 은 권한(update)과 쓰기 스위치가 모두 있어야 한다. 없으면 403, 충돌은 409.
func TestConfigPutGuards(t *testing.T) {
	h, _ := configHandler(t)
	// 쓰기 스위치가 꺼진 서비스(기본값) + editor 권한.
	h.SetConfigAuthorizer(&stubAuthorizer{actor: "editor", allow: map[string]bool{"get": true, "update": true}})
	req := httptest.NewRequest(http.MethodPut, "/api/v1/config/inefficiency-rules", strings.NewReader(rulesYAML))
	req.Header.Set("Authorization", "Bearer editor-token")
	rec := httptest.NewRecorder()
	h.SetupRoutes().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("스위치 꺼짐 status %d (403 기대): %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "CONFIG_API_WRITE_ENABLED") {
		t.Fatalf("사유에 스위치 이름이 있어야 한다: %s", rec.Body.String())
	}

	// viewer 는 update 권한이 없어 403.
	h.SetConfigAuthorizer(&stubAuthorizer{actor: "viewer", allow: map[string]bool{"get": true}})
	req = httptest.NewRequest(http.MethodPut, "/api/v1/config/inefficiency-rules", strings.NewReader(rulesYAML))
	req.Header.Set("Authorization", "Bearer viewer-token")
	rec = httptest.NewRecorder()
	h.SetupRoutes().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer PUT status %d (403 기대)", rec.Code)
	}

	// 가중치는 읽기 전용이라 403.
	h.SetConfigAuthorizer(&stubAuthorizer{actor: "editor", allow: map[string]bool{"get": true, "update": true}})
	req = httptest.NewRequest(http.MethodPut, "/api/v1/config/plugin-weights", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer editor-token")
	rec = httptest.NewRecorder()
	h.SetupRoutes().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("가중치 PUT status %d (403 기대)", rec.Code)
	}
}
