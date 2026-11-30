// Package metrics는 Metric Provider(입력 소스) 설정 선택과 운영 가드를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-22
package metrics

import (
	"strings"
	"testing"
)

// TestProviderDefaultsToPrometheus는 kind 미지정 시 prometheus 소스를 반환함을 검증한다.
func TestProviderDefaultsToPrometheus(t *testing.T) {
	reader, err := NewStorageMetricReader(MetricProviderConfig{Kind: ""})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := reader.(PrometheusStorageMetricReader); !ok {
		t.Fatalf("expected PrometheusStorageMetricReader, got %T", reader)
	}
}

// TestScenarioRequiresOptIn는 운영 오작동 방지를 위해 scenario가 명시 opt-in 없이는 시작을 거부함을 검증한다.
func TestScenarioRequiresOptIn(t *testing.T) {
	_, err := NewStorageMetricReader(MetricProviderConfig{Kind: "scenario", ScenarioPath: "x.json", AllowScenario: false})
	if err == nil {
		t.Fatal("expected refusal when scenario is not explicitly allowed")
	}
}

// TestScenarioOptInLoadsReader는 opt-in + 경로가 있으면 scenario 소스를 로드함을 검증한다.
func TestScenarioOptInLoadsReader(t *testing.T) {
	path := writeTemp(t, "scn.json", scenarioJSON)
	reader, err := NewStorageMetricReader(MetricProviderConfig{Kind: "scenario", ScenarioPath: path, AllowScenario: true})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := reader.(ScenarioStorageReader); !ok {
		t.Fatalf("expected ScenarioStorageReader, got %T", reader)
	}
}

// TestScenarioOptInRequiresPath는 opt-in이어도 경로가 없으면 거부함을 검증한다.
func TestScenarioOptInRequiresPath(t *testing.T) {
	if _, err := NewStorageMetricReader(MetricProviderConfig{Kind: "scenario", AllowScenario: true}); err == nil {
		t.Fatal("expected error when scenario path is missing")
	}
}

// TestGluesysNotImplemented는 미구현 소스를 성공으로 가장하지 않고 정직하게 거부함을 검증한다.
func TestGluesysNotImplemented(t *testing.T) {
	_, err := NewStorageMetricReader(MetricProviderConfig{Kind: "gluesys"})
	if err == nil || !strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("expected 'not implemented' error, got %v", err)
	}
}

// TestUnknownProviderKind는 알 수 없는 kind를 거부함을 검증한다.
func TestUnknownProviderKind(t *testing.T) {
	if _, err := NewStorageMetricReader(MetricProviderConfig{Kind: "banana"}); err == nil {
		t.Fatal("expected error for unknown provider kind")
	}
}
