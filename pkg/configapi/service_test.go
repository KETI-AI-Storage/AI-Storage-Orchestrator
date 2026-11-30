package configapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeBackend 는 파일·ConfigMap·CR 읽기를 흉내낸다(테스트는 클러스터 없이 돈다).
type fakeBackend struct {
	files map[string][]byte
	cms   map[string]map[string]string // "ns/name" → data
	cr    map[string][]byte            // "ns/name" → json
}

func (f *fakeBackend) ReadFile(path string) ([]byte, error) {
	b, ok := f.files[path]
	if !ok {
		return nil, os.ErrNotExist
	}
	return b, nil
}

func (f *fakeBackend) ReadConfigMap(_ context.Context, ns, name string) (map[string]string, bool, error) {
	d, ok := f.cms[ns+"/"+name]
	return d, ok, nil
}

func (f *fakeBackend) ReadCR(_ context.Context, ns, name string) ([]byte, bool, error) {
	b, ok := f.cr[ns+"/"+name]
	return b, ok, nil
}

const goodRules = `version: inefficiency-rules-test
locality: {rw_amplification_min: 1.5, remote_read_ratio_min: 0.5}
tier: {random_read_ratio_min: 0.7, small_file_ratio_min: 0.5, fsync_latency_ms_min: 5, throughput_utilization_min: 0.7, avg_io_latency_ms_min: 5, cache_hit_ratio_max: 0.5}
stage: {stage_transfer_bytes_min: 1024, temp_space_ratio_min: 0.2, metadata_ops_min: 10}
contention: {storage_wait_ratio_min: 0.2, node_util_ratio_min: 0.8, node_queue_depth_min: 2, concurrent_job_count_min: 2, fsync_latency_ms_min: 5}
`

const goodMapping = `version: tier-mapping-test
pools: {nvmepool: NVME}
logical:
  NVME: {tier: NVME, pool: nvmepool}
  HDD: {tier: HDD, pool: coldpool}
`

func newTestService(t *testing.T, be *fakeBackend, env map[string]string) *Service {
	t.Helper()
	return NewService(be, func(k string) string { return env[k] })
}

// 조회는 "모듈이 실제로 쓰는 값"을 돌려줘야 한다. 규칙·매핑은 마운트된 파일이 정본이다.
func TestGetFileBackedResources(t *testing.T) {
	dir := t.TempDir()
	rp := filepath.Join(dir, "inefficiency-rules-v1.yaml")
	mp := filepath.Join(dir, "tier-mapping-v1.yaml")
	be := &fakeBackend{files: map[string][]byte{rp: []byte(goodRules), mp: []byte(goodMapping)}}
	s := newTestService(t, be, map[string]string{"INEFFICIENCY_RULES_PATH": rp, "TIER_MAPPING_PATH": mp})

	got, err := s.Get(context.Background(), "inefficiency-rules")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Body != goodRules {
		t.Fatalf("본문이 파일과 달라서는 안 된다")
	}
	if got.Version != "inefficiency-rules-test" {
		t.Fatalf("version=%q", got.Version)
	}
	if got.SHA256 == "" || got.ETag != got.SHA256 {
		t.Fatalf("sha256·etag 가 있어야 한다: %+v", got)
	}
	if got.Source != "file:"+rp {
		t.Fatalf("source=%q", got.Source)
	}
	if !got.Writable || got.Protected != "" {
		t.Fatalf("판별 규칙은 변경 가능해야 한다: %+v", got)
	}

	m, err := s.Get(context.Background(), "tier-mapping")
	if err != nil || m.Version != "tier-mapping-test" {
		t.Fatalf("tier-mapping: %+v err %v", m, err)
	}
}

// 파일이 없으면 "없음"을 그대로 말해야 한다(지어낸 기본값·빈 성공 금지).
func TestGetMissingFileIsHonest(t *testing.T) {
	s := newTestService(t, &fakeBackend{}, map[string]string{"INEFFICIENCY_RULES_PATH": "/nope.yaml"})
	got, err := s.Get(context.Background(), "inefficiency-rules")
	if err != nil {
		t.Fatalf("조회 자체는 성공해야 한다: %v", err)
	}
	if got.Source != "absent" || got.Body != "" || got.SHA256 != "" {
		t.Fatalf("없음이 드러나야 한다: %+v", got)
	}
	if got.Note == "" {
		t.Fatal("사유가 있어야 한다")
	}
}

// ③ 가중치는 끝까지 읽기 전용이다(KPI #7 보호). CR 이 없으면 스케줄러 코드 기본값이라는 사실을 말한다.
func TestPluginWeightsReadOnly(t *testing.T) {
	s := newTestService(t, &fakeBackend{}, nil)
	got, err := s.Get(context.Background(), "plugin-weights")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Writable {
		t.Fatal("가중치는 변경 가능으로 보고되면 안 된다")
	}
	if !strings.Contains(got.Protected, "KPI #7") {
		t.Fatalf("보호 사유에 KPI #7 이 있어야 한다: %q", got.Protected)
	}
	if got.Source != "code-default" {
		t.Fatalf("CR 이 없으면 code-default 여야 한다: %+v", got)
	}
	if err := s.Validate("plugin-weights", []byte(`{"plugins":{}}`)); err == nil {
		t.Fatal("읽기 전용 리소스의 검증은 에러여야 한다")
	}
}

// 실행 조건은 정책 엔진 ConfigMap 이다. 없으면 기능이 꺼진 상태임을 말한다.
func TestExecutionConditionsFromConfigMap(t *testing.T) {
	be := &fakeBackend{cms: map[string]map[string]string{
		"apollo/runtime-policy": {"policy.json": `{"executionConditions":{"predicted.migration":false}}`},
	}}
	s := newTestService(t, be, map[string]string{"POLICY_RUNTIME_CONFIG_MAP": "runtime-policy"})
	got, err := s.Get(context.Background(), "execution-conditions")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Source != "configmap:apollo/runtime-policy#policy.json" {
		t.Fatalf("source=%q", got.Source)
	}
	if !strings.Contains(got.Body, "predicted.migration") {
		t.Fatalf("body=%q", got.Body)
	}

	empty := newTestService(t, &fakeBackend{}, nil)
	off, err := empty.Get(context.Background(), "execution-conditions")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if off.Source != "absent" || off.Note == "" {
		t.Fatalf("꺼진 상태가 드러나야 한다: %+v", off)
	}
}

// 웹훅 매핑은 ConfigMap 이 없으면 이미지 내장본이고, 오케스트레이터는 그 본문을 읽을 수 없다 — 그대로 말한다.
func TestWebhookTierRulesEmbeddedWhenNoConfigMap(t *testing.T) {
	s := newTestService(t, &fakeBackend{}, nil)
	got, err := s.Get(context.Background(), "webhook-tier-rules")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Source != "embedded" || got.Body != "" {
		t.Fatalf("내장본은 본문 없이 보고해야 한다: %+v", got)
	}
	if !strings.Contains(got.Note, "웹훅") {
		t.Fatalf("note=%q", got.Note)
	}
}

// 목록은 5종을 본문 없이 돌려준다(큰 본문을 목록에 싣지 않는다).
func TestListAllResources(t *testing.T) {
	s := newTestService(t, &fakeBackend{}, nil)
	list := s.List(context.Background())
	if len(list) != 5 {
		t.Fatalf("5종을 기대했으나 %d종", len(list))
	}
	names := map[string]bool{}
	for _, r := range list {
		names[r.Resource] = true
		if r.Body != "" {
			t.Fatalf("목록에 본문이 실려서는 안 된다: %s", r.Resource)
		}
	}
	for _, want := range []string{"inefficiency-rules", "tier-mapping", "webhook-tier-rules", "plugin-weights", "execution-conditions"} {
		if !names[want] {
			t.Fatalf("%s 가 목록에 없다", want)
		}
	}
	if _, err := s.Get(context.Background(), "nope"); err != ErrUnknownResource {
		t.Fatalf("모르는 리소스는 ErrUnknownResource: %v", err)
	}
}

// 검증은 모듈이 실제로 쓰는 로더와 같아야 한다. 통과·실패가 같은 기준이어야 한다.
func TestValidateUsesRealLoaders(t *testing.T) {
	s := newTestService(t, &fakeBackend{}, nil)
	if err := s.Validate("inefficiency-rules", []byte(goodRules)); err != nil {
		t.Fatalf("정상 규칙이 통과해야 한다: %v", err)
	}
	// 임계값 0 은 로더가 거부한다(조용한 기본값 없음).
	bad := strings.Replace(goodRules, "storage_wait_ratio_min: 0.2", "storage_wait_ratio_min: 0", 1)
	if err := s.Validate("inefficiency-rules", []byte(bad)); err == nil {
		t.Fatal("임계값 0 은 거부돼야 한다")
	}
	if err := s.Validate("tier-mapping", []byte(goodMapping)); err != nil {
		t.Fatalf("정상 매핑이 통과해야 한다: %v", err)
	}
	if err := s.Validate("tier-mapping", []byte("version: x")); err == nil {
		t.Fatal("pools·logical 없는 매핑은 거부돼야 한다")
	}
	if err := s.Validate("webhook-tier-rules", []byte(`version: v1
default_tier: NVME
rules: [{id: r1, tier: HDD}]`)); err != nil {
		t.Fatalf("정상 웹훅 규칙이 통과해야 한다: %v", err)
	}
	if err := s.Validate("webhook-tier-rules", []byte("version: v1\ndefault_tier: TAPE\nrules: []")); err == nil {
		t.Fatal("모르는 default_tier·빈 규칙은 거부돼야 한다")
	}
	if err := s.Validate("execution-conditions", []byte(`{"executionConditions":{"predicted.migration":false},"tierMapping":{"a":"nvme"}}`)); err != nil {
		t.Fatalf("정상 실행 조건이 통과해야 한다: %v", err)
	}
	if err := s.Validate("execution-conditions", []byte(`{"tierMapping":{"a":"tape"}}`)); err == nil {
		t.Fatal("모르는 계층은 거부돼야 한다")
	}
	if err := s.Validate("execution-conditions", []byte(`{"nope":1}`)); err == nil {
		t.Fatal("모르는 항목은 거부돼야 한다")
	}
}

// 저장소(ConfigMap)가 파드에 마운트돼 있으면 그 파일이 정본이고, 없으면 이미지 안 기본값이다.
// 이 덮어쓰기(overlay) 때문에 "ConfigMap 없음 = 기존 동작 그대로" 가 성립한다.
func TestOverlayPathPreferredWhenPresent(t *testing.T) {
	dir := t.TempDir()
	overlay := filepath.Join(dir, "overlay")
	if err := os.MkdirAll(overlay, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	image := filepath.Join(dir, "inefficiency-rules-v1.yaml")
	if err := os.WriteFile(image, []byte(goodRules), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	env := map[string]string{"INEFFICIENCY_RULES_PATH": image, "CONFIG_API_OVERLAY_DIR": overlay}
	be := &osBackend{}
	s := NewService(be, func(k string) string { return env[k] })

	got, err := s.Get(context.Background(), ResInefficiencyRules)
	if err != nil || got.Source != "file:"+image {
		t.Fatalf("overlay 가 없으면 이미지 경로여야 한다: %+v err %v", got, err)
	}

	op := filepath.Join(overlay, "inefficiency-rules-v1.yaml")
	next := strings.Replace(goodRules, "version: inefficiency-rules-test", "version: from-overlay", 1)
	if err := os.WriteFile(op, []byte(next), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err = s.Get(context.Background(), ResInefficiencyRules)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Source != "file:"+op || got.Version != "from-overlay" {
		t.Fatalf("overlay 파일이 정본이어야 한다: %+v", got)
	}
	if EffectivePath(func(k string) string { return env[k] }, ResInefficiencyRules) != op {
		t.Fatal("기동 시 적재도 같은 경로를 봐야 한다")
	}
}
