package configapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/tier"
)

// 파일이 바뀌면 재시작 없이 새 값이 공개된다. 잘못된 값은 공개되지 않고 이전 값이 유지되며 이력에 rejected 로 남는다.
func TestReloaderPublishesValidAndKeepsPreviousOnInvalid(t *testing.T) {
	dir := t.TempDir()
	rp := filepath.Join(dir, "inefficiency-rules-v1.yaml")
	mp := filepath.Join(dir, "tier-mapping-v1.yaml")
	if err := os.WriteFile(rp, []byte(goodRules), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(mp, []byte(goodMapping), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	w := &writeFake{fakeBackend: fakeBackend{files: map[string][]byte{}}}
	s := NewService(&osBackend{}, func(k string) string {
		switch k {
		case "INEFFICIENCY_RULES_PATH":
			return rp
		case "TIER_MAPPING_PATH":
			return mp
		}
		return ""
	})
	s.SetRecorder(w)
	r := NewReloader(s, 10*time.Millisecond)
	r.Logf = func(string, ...interface{}) {}

	// 첫 적재: 두 값이 공개된다.
	if n := r.Once(context.Background()); n != 2 {
		t.Fatalf("첫 적재에서 2건 공개를 기대했으나 %d건", n)
	}
	if metrics.Live() == nil || metrics.Live().Version != "inefficiency-rules-test" {
		t.Fatalf("규칙이 공개되지 않았다: %+v", metrics.Live())
	}
	if tier.Live() == nil || tier.Live().Version != "tier-mapping-test" {
		t.Fatalf("매핑이 공개되지 않았다: %+v", tier.Live())
	}

	// 유효한 변경: 새 값이 공개된다.
	next := strings.Replace(goodRules, "version: inefficiency-rules-test", "version: inefficiency-rules-next", 1)
	if err := os.WriteFile(rp, []byte(next), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if n := r.Once(context.Background()); n != 1 {
		t.Fatalf("변경 1건 공개를 기대했으나 %d건", n)
	}
	if metrics.Live().Version != "inefficiency-rules-next" {
		t.Fatalf("새 값이 공개돼야 한다: %s", metrics.Live().Version)
	}

	// 잘못된 변경: 공개하지 않고 이전 값을 유지하며 rejected 이력을 남긴다.
	if err := os.WriteFile(rp, []byte("version: broken"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if n := r.Once(context.Background()); n != 0 {
		t.Fatalf("잘못된 값은 공개하지 않아야 하나 %d건", n)
	}
	if metrics.Live().Version != "inefficiency-rules-next" {
		t.Fatalf("이전 값이 유지돼야 한다: %s", metrics.Live().Version)
	}
	found := false
	for _, rec := range w.records {
		if rec.Result == "rejected" && rec.Resource == ResInefficiencyRules && rec.Actor == ReloaderActor {
			found = true
		}
	}
	if !found {
		t.Fatalf("모듈이 거부한 사실이 이력에 남아야 한다: %+v", w.records)
	}

	// 같은 내용이면 다시 공개하지 않는다(이력·로그 소음 방지).
	if err := os.WriteFile(rp, []byte(next), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = r.Once(context.Background())
	if n := r.Once(context.Background()); n != 0 {
		t.Fatalf("내용이 같으면 0건이어야 하나 %d건", n)
	}
}

// osBackend 는 실제 파일을 읽는다(ConfigMap·CR 은 없음).
type osBackend struct{}

func (osBackend) ReadFile(path string) ([]byte, error) { return os.ReadFile(path) }
func (osBackend) ReadConfigMap(context.Context, string, string) (map[string]string, bool, error) {
	return nil, false, nil
}
func (osBackend) ReadCR(context.Context, string, string) ([]byte, bool, error) {
	return nil, false, nil
}
