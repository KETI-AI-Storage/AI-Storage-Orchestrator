// Package metrics의 Metric Provider는 입력 소스를 설정으로만 교체할 수 있게 한다.
//
// 정책·Scheduler·closed loop 코드는 입력 소스를 몰라도 되며, 어떤 소스든 StorageCollector가
// 동일한 StorageSnapshotV1을 만든다(소스 교체 시 하류 코드 무변경). 소스 종류는 다음과 같다.
//   - prometheus: 실제 telemetry backend(기본값)
//   - scenario:   YAML·JSON 시나리오 입력(개발/검증용, quality=estimated). 운영 오작동 방지를
//     위해 명시 opt-in 없이는 시작을 거부한다.
//   - gluesys:    향후 Gluesys API(미구현 — 성공을 가장하지 않고 정직하게 거부).
//
// Author: 미정 <미정>
// Created: 2026-09-22
package metrics

import (
	"fmt"
	"strings"
)

// MetricProviderConfig는 입력 소스 선택 설정이다. 소스는 코드가 아니라 설정으로만 바꾼다.
type MetricProviderConfig struct {
	// Kind는 prometheus | scenario | gluesys. 빈 값은 prometheus로 간주한다.
	Kind string
	// PrometheusURL은 prometheus 소스의 엔드포인트다.
	PrometheusURL string
	// ScenarioPath는 scenario 소스의 YAML·JSON 파일 경로다.
	ScenarioPath string
	// AllowScenario는 운영에서 scenario 소스가 실수로 활성화되는 것을 막는 명시 opt-in이다.
	AllowScenario bool
}

// NewStorageMetricReader는 설정에 따라 입력 소스 Reader를 선택한다.
// 미구현 소스(gluesys)와 opt-in 없는 scenario는 성공을 가장하지 않고 오류로 시작을 거부한다.
func NewStorageMetricReader(cfg MetricProviderConfig) (StorageMetricReader, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Kind)) {
	case "", "prometheus":
		return PrometheusStorageMetricReader{Endpoint: cfg.PrometheusURL}, nil
	case "scenario":
		if !cfg.AllowScenario {
			return nil, fmt.Errorf("scenario metric provider requires explicit opt-in (set AllowScenario/METRIC_PROVIDER_ALLOW_SCENARIO=true); refusing to start in this configuration")
		}
		if strings.TrimSpace(cfg.ScenarioPath) == "" {
			return nil, fmt.Errorf("scenario metric provider requires a scenario file path (METRIC_SCENARIO_PATH)")
		}
		return NewScenarioStorageReader(cfg.ScenarioPath)
	case "gluesys":
		return nil, fmt.Errorf("gluesys metric provider not implemented; configure prometheus or scenario")
	default:
		return nil, fmt.Errorf("unknown metric provider kind %q (expected prometheus, scenario, or gluesys)", cfg.Kind)
	}
}
