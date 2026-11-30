// Package types는 StorageSnapshot fixture replay 역직렬화를 검증한다.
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

// TestStorageSnapshotFixtureReplay는 공통 계약 fixture가 Go 타입으로 재생되는지 검증한다.
func TestStorageSnapshotFixtureReplay(t *testing.T) {
	path := filepath.Join("..", "..", "..", "apollo", "common", "contracts", "metric", "v1", "fixtures", "valid.json")
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var snapshot StorageSnapshotV1
	if err := json.Unmarshal(payload, &snapshot); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if snapshot.APIVersion != StorageSnapshotAPIVersionV1 || snapshot.Metrics.WriteIOPS.Value != nil || snapshot.Metrics.WriteIOPS.Availability != "unavailable" {
		t.Fatalf("fixture replay = %#v", snapshot)
	}
}

// TestStorageSnapshotV09RoundTrip는 v2.9 확장 fixture(연결정보·볼륨별·노드 지표·partial/사유)가
// Go 타입을 거쳐도 필드 손실 없이 왕복하는지 검증한다.
func TestStorageSnapshotV09RoundTrip(t *testing.T) {
	path := filepath.Join("..", "..", "..", "apollo", "common", "contracts", "metric", "v1", "fixtures", "valid-v09.json")
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var snapshot StorageSnapshotV1
	if err := json.Unmarshal(payload, &snapshot); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	out, err := json.Marshal(&snapshot)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var want, got map[string]interface{}
	_ = json.Unmarshal(payload, &want)
	_ = json.Unmarshal(out, &got)
	wb, _ := json.Marshal(want)
	gb, _ := json.Marshal(got)
	if string(wb) != string(gb) {
		t.Fatalf("round trip mismatch\nwant=%s\n got=%s", wb, gb)
	}
	if snapshot.Metrics.CacheHitRatio.Availability != "partial" || snapshot.Metrics.CacheHitRatio.Reason == "" {
		t.Fatalf("partial sample lost reason: %#v", snapshot.Metrics.CacheHitRatio)
	}
	if snapshot.Connection == nil || len(snapshot.Connection.Volumes) != 1 || snapshot.Connection.Volumes[0].PVCUID == "" {
		t.Fatalf("connection volumes lost: %#v", snapshot.Connection)
	}
}
