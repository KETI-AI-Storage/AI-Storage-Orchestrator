// Package metrics는 StorageSnapshot 실제 관측값 조립을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package metrics

import (
	"context"
	"testing"
)

type partialReader struct{}

func (partialReader) ReadStorageMetrics(context.Context, StorageIdentity) (StorageMetricObservation, error) {
	readIOPS, writeIOPS, readBPS, writeBPS := 10.0, 5.0, 1000.0, 500.0
	return StorageMetricObservation{ReadIOPS: &readIOPS, WriteIOPS: &writeIOPS, ReadThroughputBPS: &readBPS, WriteThroughputBPS: &writeBPS, Source: "prometheus"}, nil
}

// TestCollectMarksUnavailableMetrics는 수집되지 않은 지표를 0 대신 unavailable로 기록하는지 검증한다.
func TestCollectMarksUnavailableMetrics(t *testing.T) {
	collector := StorageCollector{Reader: partialReader{}}
	snapshot, err := collector.Collect(context.Background(), StorageIdentity{Pod: "ml/train", Node: "node-a", PVC: "ml/data", TraceID: "trace", ContextID: "ctx"})
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	if snapshot.Metrics.QueueDepth.Value != nil || snapshot.Metrics.QueueDepth.Availability != "unavailable" {
		t.Fatalf("queue depth = %#v", snapshot.Metrics.QueueDepth)
	}
	if snapshot.Metrics.ReadWriteRatio.Value == nil || *snapshot.Metrics.ReadWriteRatio.Value != 2 {
		t.Fatalf("read/write ratio = %#v", snapshot.Metrics.ReadWriteRatio)
	}
	if snapshot.Metrics.AverageIOSizeBytes.Value == nil || *snapshot.Metrics.AverageIOSizeBytes.Value != 100 {
		t.Fatalf("average I/O size = %#v", snapshot.Metrics.AverageIOSizeBytes)
	}
}

type estimatedReader struct{}

func (estimatedReader) ReadStorageMetrics(context.Context, StorageIdentity) (StorageMetricObservation, error) {
	readIOPS := 3.0
	return StorageMetricObservation{ReadIOPS: &readIOPS, Source: "scenario:normal", Quality: "estimated"}, nil
}

// TestCollectSetsMeasuredAndMissingQuality는 값이 있으면 measured, 없으면 missing quality를 기록하는지 검증한다.
func TestCollectSetsMeasuredAndMissingQuality(t *testing.T) {
	collector := StorageCollector{Reader: partialReader{}}
	snapshot, err := collector.Collect(context.Background(), StorageIdentity{Pod: "ml/train", Node: "node-a", PVC: "ml/data", TraceID: "trace", ContextID: "ctx"})
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	if snapshot.Metrics.ReadIOPS.Quality != "measured" {
		t.Fatalf("read_iops quality = %q, want measured", snapshot.Metrics.ReadIOPS.Quality)
	}
	if snapshot.Metrics.QueueDepth.Quality != "missing" {
		t.Fatalf("queue_depth quality = %q, want missing", snapshot.Metrics.QueueDepth.Quality)
	}
	if snapshot.Metrics.ReadWriteRatio.Quality != "measured" {
		t.Fatalf("read_write_ratio quality = %q, want measured", snapshot.Metrics.ReadWriteRatio.Quality)
	}
}

// TestCollectSetsEstimatedQuality는 reader가 estimated로 표시하면 값이 있는 지표가 estimated가 되는지 검증한다.
func TestCollectSetsEstimatedQuality(t *testing.T) {
	collector := StorageCollector{Reader: estimatedReader{}}
	snapshot, err := collector.Collect(context.Background(), StorageIdentity{Pod: "p", Node: "n", PVC: "v", TraceID: "t", ContextID: "c"})
	if err != nil {
		t.Fatalf("Collect() error = %v", err)
	}
	if snapshot.Metrics.ReadIOPS.Quality != "estimated" {
		t.Fatalf("read_iops quality = %q, want estimated", snapshot.Metrics.ReadIOPS.Quality)
	}
	if snapshot.Metrics.QueueDepth.Quality != "missing" {
		t.Fatalf("queue_depth quality = %q, want missing", snapshot.Metrics.QueueDepth.Quality)
	}
}
