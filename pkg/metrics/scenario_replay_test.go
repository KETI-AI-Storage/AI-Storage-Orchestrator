// Package metrics는 배포용 시나리오 파일(정상·병목·누락)이 기대 Snapshot을 만드는지 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-22
package metrics

import (
	"context"
	"path/filepath"
	"testing"
)

const scenarioPod = "keti-workload/prep-4417-decode-2"

// TestScenarioNormalReplay는 정상 시나리오가 낮은 queue depth를 estimated로 만드는지 검증한다.
func TestScenarioNormalReplay(t *testing.T) {
	reader, err := NewScenarioStorageReader(filepath.Join("..", "..", "scenarios", "normal.json"))
	if err != nil {
		t.Fatalf("reader: %v", err)
	}
	snap, err := StorageCollector{Reader: reader}.Collect(context.Background(), StorageIdentity{Pod: scenarioPod, Node: "n", PVC: "v", TraceID: "t", ContextID: "c"})
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if snap.Metrics.QueueDepth.Value == nil || *snap.Metrics.QueueDepth.Value != 4 || snap.Metrics.QueueDepth.Quality != "estimated" {
		t.Fatalf("normal queue_depth = %#v", snap.Metrics.QueueDepth)
	}
	if snap.Metrics.CacheHitRatio.Quality != "estimated" {
		t.Fatalf("normal cache_hit_ratio quality = %q", snap.Metrics.CacheHitRatio.Quality)
	}
}

// TestScenarioCongestionReplay는 병목 시나리오가 높은 queue depth/storage wait를 만드는지 검증한다.
func TestScenarioCongestionReplay(t *testing.T) {
	reader, err := NewScenarioStorageReader(filepath.Join("..", "..", "scenarios", "storage-congestion.json"))
	if err != nil {
		t.Fatalf("reader: %v", err)
	}
	snap, err := StorageCollector{Reader: reader}.Collect(context.Background(), StorageIdentity{Pod: scenarioPod, Node: "n", PVC: "v", TraceID: "t", ContextID: "c"})
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if snap.Metrics.QueueDepth.Value == nil || *snap.Metrics.QueueDepth.Value != 32 {
		t.Fatalf("congestion queue_depth = %#v", snap.Metrics.QueueDepth)
	}
	if snap.Metrics.StorageWaitRatio.Value == nil || *snap.Metrics.StorageWaitRatio.Value != 0.35 {
		t.Fatalf("congestion storage_wait_ratio = %#v", snap.Metrics.StorageWaitRatio)
	}
}

// TestScenarioMissingReplay는 누락 시나리오가 미지정 지표를 0이 아닌 missing으로 남기는지 검증한다.
func TestScenarioMissingReplay(t *testing.T) {
	reader, err := NewScenarioStorageReader(filepath.Join("..", "..", "scenarios", "missing-metric.json"))
	if err != nil {
		t.Fatalf("reader: %v", err)
	}
	snap, err := StorageCollector{Reader: reader}.Collect(context.Background(), StorageIdentity{Pod: scenarioPod, Node: "n", PVC: "v", TraceID: "t", ContextID: "c"})
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if snap.Metrics.ReadIOPS.Quality != "estimated" || snap.Metrics.ReadIOPS.Value == nil {
		t.Fatalf("missing scenario read_iops should be estimated = %#v", snap.Metrics.ReadIOPS)
	}
	if snap.Metrics.WriteIOPS.Availability != "unavailable" || snap.Metrics.WriteIOPS.Quality != "missing" || snap.Metrics.WriteIOPS.Value != nil {
		t.Fatalf("missing scenario write_iops should be missing = %#v", snap.Metrics.WriteIOPS)
	}
	if snap.Metrics.CacheHitRatio.Quality != "missing" {
		t.Fatalf("missing scenario cache_hit_ratio should be missing = %#v", snap.Metrics.CacheHitRatio)
	}
}
