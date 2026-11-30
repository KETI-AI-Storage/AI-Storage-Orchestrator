// Package apis는 YAML 규칙이 Context diagnosis 기록까지 전달되는지 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package apis

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/types"
)

func TestDiagnosisHandlerReceivesStartupYAMLRules(t *testing.T) {
	path := t.TempDir() + "/rules.yaml"
	if err := os.WriteFile(path, []byte("version: test-v1\ntier_mismatch_queue_depth: 20\nstage_transfer_bytes: 100\nstorage_wait_ratio: 0.9\nfsync_latency_ms: 50\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rules, err := metrics.LoadDiagnosisThresholds(path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := controller.NewFileContextStore("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(context.Background(), &types.ContextEnvelopeV1{ContextID: "ctx", TraceID: "trace", Scope: types.ContextScope{RunID: "run", StageID: "stage"}}, 0); err != nil {
		t.Fatal(err)
	}
	handler := NewHandlerWithDiagnosis(nil, nil, nil, nil, nil, nil, nil, nil, &controller.DiagnosisService{Store: store, Rules: rules})
	value := 10.0
	payload := diagnosisRecordRequest{Snapshot: types.StorageSnapshotV1{ContextID: "ctx", Metrics: types.StorageSnapshotMetrics{QueueDepth: types.MetricSample{Value: &value, Availability: "available", Source: "test"}}}, Input: metrics.DiagnosisInput{CurrentTier: "HDD", RecommendedTier: "NVME"}}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/v1/contexts/diagnosis", bytes.NewReader(body))
	response := httptest.NewRecorder()
	handler.SetupRoutes().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	updated, err := store.Get(context.Background(), "ctx")
	if err != nil || updated.Diagnosis == nil || updated.Diagnosis.PrimaryCause != "unknown" {
		t.Fatalf("rules were not applied: %#v err=%v", updated, err)
	}
}
