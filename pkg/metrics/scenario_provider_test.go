// Package metrics는 scenario Metric Provider(시나리오 입력 소스)를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-22
package metrics

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

const scenarioJSON = `{"scenario_id":"storage-congestion","schema_version":"scenario.metric.v1","observations":[{"pod":"keti-workload/prep-4417-decode-2","read_iops":18000,"write_iops":420,"queue_depth":32,"storage_wait_ratio":0.35}]}`

const scenarioYAML = "scenario_id: normal\nschema_version: scenario.metric.v1\nobservations:\n  - pod: ml/trainer\n    read_iops: 100\n    cache_hit_ratio: 0.9\n"

func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

// TestScenarioReaderJSONEstimated는 JSON 시나리오 값이 estimated quality로 조립됨을 검증한다.
func TestScenarioReaderJSONEstimated(t *testing.T) {
	reader, err := NewScenarioStorageReader(writeTemp(t, "scn.json", scenarioJSON))
	if err != nil {
		t.Fatalf("NewScenarioStorageReader: %v", err)
	}
	collector := StorageCollector{Reader: reader}
	snap, err := collector.Collect(context.Background(), StorageIdentity{Pod: "keti-workload/prep-4417-decode-2", Node: "worker-02", PVC: "dataset-pvc", TraceID: "t", ContextID: "c"})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if snap.Metrics.ReadIOPS.Value == nil || *snap.Metrics.ReadIOPS.Value != 18000 || snap.Metrics.ReadIOPS.Quality != "estimated" {
		t.Fatalf("read_iops = %#v", snap.Metrics.ReadIOPS)
	}
	if snap.Metrics.StorageWaitRatio.Quality != "estimated" || snap.Metrics.StorageWaitRatio.Value == nil {
		t.Fatalf("storage_wait_ratio = %#v", snap.Metrics.StorageWaitRatio)
	}
	// 미지정 지표는 날조하지 않고 missing이어야 한다.
	if snap.Metrics.CacheHitRatio.Availability != "unavailable" || snap.Metrics.CacheHitRatio.Quality != "missing" {
		t.Fatalf("cache_hit_ratio should be missing = %#v", snap.Metrics.CacheHitRatio)
	}
	if snap.Metrics.ReadIOPS.Source != "scenario:storage-congestion" {
		t.Fatalf("source = %q", snap.Metrics.ReadIOPS.Source)
	}
}

// TestScenarioReaderYAML는 YAML 시나리오도 동일 경로로 파싱됨을 검증한다.
func TestScenarioReaderYAML(t *testing.T) {
	reader, err := NewScenarioStorageReader(writeTemp(t, "scn.yaml", scenarioYAML))
	if err != nil {
		t.Fatalf("NewScenarioStorageReader: %v", err)
	}
	obs, err := reader.ReadStorageMetrics(context.Background(), StorageIdentity{Pod: "ml/trainer"})
	if err != nil {
		t.Fatalf("ReadStorageMetrics: %v", err)
	}
	if obs.ReadIOPS == nil || *obs.ReadIOPS != 100 || obs.Quality != "estimated" {
		t.Fatalf("obs = %#v", obs)
	}
}

// TestScenarioReaderUnknownPod는 없는 pod는 날조 없이 오류를 반환함을 검증한다.
func TestScenarioReaderUnknownPod(t *testing.T) {
	reader, err := NewScenarioStorageReader(writeTemp(t, "scn.json", scenarioJSON))
	if err != nil {
		t.Fatalf("NewScenarioStorageReader: %v", err)
	}
	if _, err := reader.ReadStorageMetrics(context.Background(), StorageIdentity{Pod: "unknown/pod"}); err == nil {
		t.Fatal("expected error for unknown pod, got nil")
	}
}
