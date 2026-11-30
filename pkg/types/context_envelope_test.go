// Package types는 ContextEnvelopeV1의 workload{} 계약(스펙 §4.2)을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-22
package types

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestContextEnvelopeWorkloadRoundTrip은 workload{}가 디코드·인코드에서 보존됨을 검증한다.
func TestContextEnvelopeWorkloadRoundTrip(t *testing.T) {
	payload := `{"api_version":"context.apollo.keti/v1","context_id":"ctx-01","revision":1,"trace_id":"t","producer":{"service":"s","version":"v1"},"scope":{"namespace":"ns","run_id":"r","stage_id":"decode"},"workload":{"namespace":"ns","kind":"Workflow","name":"prep-4417","uid":"wf-uid","pod_name":"prep-4417-decode-2","pod_uid":"pod-uid"},"storage_ready":true,"created_at":"2026-09-01T00:00:00Z","updated_at":"2026-09-01T00:00:00Z","expires_at":"2026-09-01T00:02:00Z"}`
	var env ContextEnvelopeV1
	if err := json.Unmarshal([]byte(payload), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if env.Workload == nil {
		t.Fatal("workload dropped during decode")
	}
	if env.Workload.Kind != "Workflow" || env.Workload.Name != "prep-4417" || env.Workload.PodUID != "pod-uid" || env.Workload.PodName != "prep-4417-decode-2" {
		t.Fatalf("workload fields lost: %+v", env.Workload)
	}
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(out), "\"pod_uid\":\"pod-uid\"") {
		t.Fatalf("workload not re-serialized: %s", out)
	}
}

// TestContextEnvelopeWithoutWorkloadOmitted는 workload가 없으면 JSON에서 생략됨을 검증한다(하위호환).
func TestContextEnvelopeWithoutWorkloadOmitted(t *testing.T) {
	env := ContextEnvelopeV1{APIVersion: "context.apollo.keti/v1", ContextID: "ctx-01", Revision: 1, TraceID: "t"}
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(out), "\"workload\"") {
		t.Fatalf("workload should be omitted when nil: %s", out)
	}
}

// TestContextStorageReadyUnknownPreserved: storage_ready를 모르는 생산자(웹훅 Workflow CREATE)의 Context는
// 필드가 없어야 하고 false로 바뀌면 안 된다 — 스케줄러 P4가 false를 "스토리지 미준비"로 차단하기 때문(v2.9 결함).
func TestContextStorageReadyUnknownPreserved(t *testing.T) {
	var env ContextEnvelopeV1
	if err := json.Unmarshal([]byte(`{"api_version":"context.apollo.keti/v1","context_id":"c","revision":1,"trace_id":"t"}`), &env); err != nil {
		t.Fatal(err)
	}
	if env.StorageReady != nil {
		t.Fatalf("absent storage_ready must stay unknown(nil), got %v", *env.StorageReady)
	}
	out, _ := json.Marshal(env)
	if strings.Contains(string(out), "storage_ready") {
		t.Fatalf("unknown storage_ready must be omitted: %s", out)
	}
	for _, v := range []string{"true", "false"} {
		var e ContextEnvelopeV1
		if err := json.Unmarshal([]byte(`{"storage_ready":`+v+`}`), &e); err != nil || e.StorageReady == nil {
			t.Fatalf("explicit %s lost: %v", v, err)
		}
		out, _ := json.Marshal(e)
		if !strings.Contains(string(out), `"storage_ready":`+v) {
			t.Fatalf("explicit %s not re-serialized: %s", v, out)
		}
	}
}
