// Package matching은 Match weight-profile 파일 위치(절대경로·이미지 포함)와 실제 적용을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-10-07
package matching

import (
	"os"
	"path/filepath"
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

// 회귀(2026-10-07): 기본 경로가 상대경로 "config/match-weights-v1.yaml"이라 컨테이너(CWD=/root, 파일 미포함)에서
// 읽기에 실패하고 균등 0.25로 조용히 대체됐다. 기본 경로는 이미지의 /configs 아래 절대경로여야 한다.
func TestWeightsPathDefaultIsAbsoluteUnderConfigs(t *testing.T) {
	t.Setenv("MATCH_WEIGHTS_PATH", "")
	if got := WeightsPath(); got != "/configs/match-weights-v1.yaml" {
		t.Fatalf("WeightsPath() = %q, want /configs/match-weights-v1.yaml", got)
	}
	t.Setenv("MATCH_WEIGHTS_PATH", "/tmp/custom.yaml")
	if got := WeightsPath(); got != "/tmp/custom.yaml" {
		t.Fatalf("WeightsPath() with env = %q", got)
	}
}

// Dockerfile 은 configs/ 를 /configs 로 복사한다. 가중치 파일이 repo 의 configs/ 아래에 있어야 이미지에 포함된다.
func TestRepoWeightsFileShipsUnderConfigs(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "match-weights-v1.yaml")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("weights file must live at configs/match-weights-v1.yaml: %v", err)
	}
	for _, profile := range []string{"default", "tier-mismatch", "io-congestion", "migration-policy"} {
		if _, err := LoadWeightProfileErr(path, profile); err != nil {
			t.Fatalf("profile %q not loadable: %v", profile, err)
		}
	}
}

// 읽기 실패는 에러로 드러나야 한다(조용한 균등 대체 금지).
func TestLoadWeightProfileErrReportsMissingFileAndProfile(t *testing.T) {
	if _, err := LoadWeightProfileErr("/nonexistent/w.yaml", "default"); err == nil {
		t.Fatal("missing file must return error")
	}
	path := writeWeights(t, "version: v\nprofiles:\n  default: {tier_fit: 1, headroom: 0, congestion: 0, move_cost: 0}\n")
	if _, err := LoadWeightProfileErr(path, "no-such-profile"); err == nil {
		t.Fatal("missing profile must return error")
	}
}

// Weights 미지정 Engine 은 WeightsPath() 파일의 default profile 을 실제로 적용해야 한다.
func TestEngineAppliesDefaultProfileFromWeightsPath(t *testing.T) {
	path := writeWeights(t, "version: v\nprofiles:\n  default: {tier_fit: 0.7, headroom: 0.1, congestion: 0.1, move_cost: 0.1}\n")
	t.Setenv("MATCH_WEIGHTS_PATH", path)
	res := Engine{}.Score(Input{
		Context:      &types.ContextEnvelopeV1{TraceID: "t", ContextID: "c", Revision: 1},
		Snapshot:     &types.StorageSnapshotV1{},
		RequiredTier: "NVME",
		Nodes:        []NodeCapability{{Node: "n1", Tiers: []string{"NVME"}}},
	})
	if len(res.Candidates) == 0 {
		t.Fatal("no candidates")
	}
	if w := res.Candidates[0].Components.TierFit.Weight; w != 0.7 {
		t.Fatalf("tier_fit weight = %v, want 0.7 from weights file", w)
	}
}

func writeWeights(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "w.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
