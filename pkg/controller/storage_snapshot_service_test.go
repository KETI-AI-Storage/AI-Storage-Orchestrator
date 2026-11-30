// Package controller는 StorageSnapshot Context CAS 갱신을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package controller

import (
	"context"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/types"
)

type snapshotReader struct{}

func (snapshotReader) ReadStorageMetrics(context.Context, metrics.StorageIdentity) (metrics.StorageMetricObservation, error) {
	read := 10.0
	return metrics.StorageMetricObservation{ReadIOPS: &read, Source: "fixture-replay"}, nil
}

// TestCaptureAndUpdateUpdatesContextCAS는 Snapshot 참조가 Context revision과 함께 갱신되는지 검증한다.
func TestCaptureAndUpdateUpdatesContextCAS(t *testing.T) {
	store, err := NewFileContextStore("")
	if err != nil {
		t.Fatalf("NewFileContextStore() error = %v", err)
	}
	initial, err := store.Put(context.Background(), &types.ContextEnvelopeV1{ContextID: "ctx-1", TraceID: "trace-1", Producer: types.ContextProducer{Service: "test", Version: "v1"}, Scope: types.ContextScope{Namespace: "ml", RunID: "run-1", StageID: "train"}}, 0)
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	service := StorageSnapshotService{Store: store, Collector: metrics.StorageCollector{Reader: snapshotReader{}, Now: func() time.Time { return time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC) }}}
	snapshot, updated, err := service.CaptureAndUpdate(context.Background(), metrics.StorageIdentity{Pod: "ml/train", Node: "node-a", PVC: "ml/data", TraceID: "trace-1", ContextID: "ctx-1"})
	if err != nil {
		t.Fatalf("CaptureAndUpdate() error = %v", err)
	}
	if updated.Revision != initial.Revision+1 || updated.StorageSnapshotRef != snapshot.SnapshotID+"@1" {
		t.Fatalf("updated context = %#v", updated)
	}
	if snapshot.Metrics.WriteIOPS.Availability != "unavailable" || snapshot.Metrics.WriteIOPS.Value != nil {
		t.Fatalf("수집 불가 지표 = %#v", snapshot.Metrics.WriteIOPS)
	}
}
