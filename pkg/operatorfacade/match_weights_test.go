// Package operatorfacade는 closed loop [P3] Match 가 weight 파일의 migration-policy profile 을 쓰는지 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-10-07
package operatorfacade

import (
	"os"
	"path/filepath"
	"testing"

	"ai-storage-orchestrator/pkg/matching"
)

// 회귀(2026-10-07): closed loop 은 파일 로드가 컨테이너에서 실패하는 문제를 피하려고 migration-policy 값을
// 코드에 하드코딩했다(파일과 이중 관리). 파일이 있으면 파일의 migration-policy profile 이 정본이어야 한다.
func TestMigrationMatchWeightsComeFromWeightsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w.yaml")
	body := "version: v\nprofiles:\n  migration-policy: {tier_fit: 0.4, headroom: 0.3, congestion: 0.2, move_cost: 0.1}\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MATCH_WEIGHTS_PATH", path)
	weights, source := migrationMatchWeights()
	if source != path {
		t.Fatalf("source = %q, want %q", source, path)
	}
	want := map[string]float64{"tier_fit": 0.4, "headroom": 0.3, "congestion": 0.2, "move_cost": 0.1}
	for k, v := range want {
		if weights[k] != v {
			t.Fatalf("weights[%s] = %v, want %v (from file)", k, weights[k], v)
		}
	}
}

// 파일을 못 읽으면 균등 0.25 가 아니라 명시적 내장값을 쓰고, source 로 그 사실을 드러낸다.
func TestMigrationMatchWeightsFallbackIsExplicitBuiltin(t *testing.T) {
	t.Setenv("MATCH_WEIGHTS_PATH", "/nonexistent/match-weights.yaml")
	weights, source := migrationMatchWeights()
	if source != "builtin" {
		t.Fatalf("source = %q, want builtin", source)
	}
	// 내장값은 정본 파일의 migration-policy 프로필과 같아야 한다(7 component).
	file, err := matching.LoadWeightProfileErr(filepath.Join("..", "..", "configs", "match-weights-v1.yaml"), "migration-policy")
	if err != nil {
		t.Fatal(err)
	}
	if len(weights) != len(file) {
		t.Fatalf("builtin %v vs file %v", weights, file)
	}
	for k, v := range file {
		if weights[k] != v {
			t.Fatalf("builtin migration-policy[%s]=%v, file=%v", k, weights[k], v)
		}
	}
}
