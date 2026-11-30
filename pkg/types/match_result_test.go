// Package types는 MatchResult fixture replay를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package types

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestMatchResultFixtureReplay는 공통 MatchResult fixture가 Go 타입으로 재생되는지 검증한다.
func TestMatchResultFixtureReplay(t *testing.T) {
	payload, err := os.ReadFile(filepath.Join("..", "..", "..", "apollo", "common", "contracts", "match", "v1", "fixtures", "valid.json"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var result MatchResultV1
	if err := json.Unmarshal(payload, &result); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if result.APIVersion != MatchResultAPIVersionV1 || result.Candidates[0].FinalScore == nil {
		t.Fatalf("fixture replay = %#v", result)
	}
}
