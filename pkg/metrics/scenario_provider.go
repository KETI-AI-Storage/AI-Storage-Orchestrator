// Package metrics의 scenario provider는 YAML·JSON 시나리오 입력을 estimated 관측으로 변환한다.
//
// 실제 스토리지 연동 전, 전체 데이터 흐름을 검증하기 위한 입력 소스다. 시나리오 값은
// 실측이 아니므로 항상 quality=estimated, source=scenario:<id>로 표시하며 미지정 지표는
// 날조하지 않고 missing으로 남긴다.
//
// Author: 미정 <미정>
// Created: 2026-09-22
package metrics

import (
	"context"
	"fmt"
	"os"

	"sigs.k8s.io/yaml"
)

// scenarioFile은 시나리오 파일(YAML 또는 JSON)의 최상위 구조다.
type scenarioFile struct {
	ScenarioID    string                `json:"scenario_id"`
	SchemaVersion string                `json:"schema_version"`
	Observations  []scenarioObservation `json:"observations"`
}

// scenarioObservation은 pod 단위 시나리오 관측값이다. 지정하지 않은 지표는 nil→missing이다.
type scenarioObservation struct {
	Pod                         string   `json:"pod"`
	ReadIOPS                    *float64 `json:"read_iops,omitempty"`
	WriteIOPS                   *float64 `json:"write_iops,omitempty"`
	ReadThroughputBPS           *float64 `json:"read_throughput_bps,omitempty"`
	WriteThroughputBPS          *float64 `json:"write_throughput_bps,omitempty"`
	QueueDepth                  *float64 `json:"queue_depth,omitempty"`
	CacheHitRatio               *float64 `json:"cache_hit_ratio,omitempty"`
	RWAmplification             *float64 `json:"rw_amplification,omitempty"`
	RereadDiscardRatio          *float64 `json:"reread_discard_ratio,omitempty"`
	SmallFileRatio              *float64 `json:"small_file_ratio,omitempty"`
	MetadataOps                 *float64 `json:"metadata_ops,omitempty"`
	TempSpacePeakBytes          *float64 `json:"temp_space_peak_bytes,omitempty"`
	DecompressionExpansionRatio *float64 `json:"decompression_expansion_ratio,omitempty"`
	StorageWaitRatio            *float64 `json:"storage_wait_ratio,omitempty"`
	FsyncLatencyMS              *float64 `json:"fsync_latency_ms,omitempty"`
}

// ScenarioStorageReader는 시나리오 파일을 읽어 pod별 estimated 관측을 반환하는 입력 소스다.
type ScenarioStorageReader struct {
	scenarioID   string
	observations map[string]scenarioObservation
}

// NewScenarioStorageReader는 YAML 또는 JSON 시나리오 파일을 읽어 Reader를 만든다.
// sigs.k8s.io/yaml은 JSON을 YAML의 부분집합으로 처리하므로 두 형식을 동일 경로로 파싱한다.
func NewScenarioStorageReader(path string) (ScenarioStorageReader, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return ScenarioStorageReader{}, fmt.Errorf("read scenario file: %w", err)
	}
	var file scenarioFile
	if err := yaml.Unmarshal(contents, &file); err != nil {
		return ScenarioStorageReader{}, fmt.Errorf("parse scenario file: %w", err)
	}
	if file.ScenarioID == "" {
		return ScenarioStorageReader{}, fmt.Errorf("scenario file missing scenario_id")
	}
	observations := make(map[string]scenarioObservation, len(file.Observations))
	for _, obs := range file.Observations {
		if obs.Pod == "" {
			return ScenarioStorageReader{}, fmt.Errorf("scenario %q has an observation without pod", file.ScenarioID)
		}
		observations[obs.Pod] = obs
	}
	return ScenarioStorageReader{scenarioID: file.ScenarioID, observations: observations}, nil
}

// ReadStorageMetrics는 pod에 해당하는 시나리오 관측을 estimated로 반환한다. 없으면 오류다(날조 금지).
func (r ScenarioStorageReader) ReadStorageMetrics(_ context.Context, identity StorageIdentity) (StorageMetricObservation, error) {
	obs, ok := r.observations[identity.Pod]
	if !ok {
		return StorageMetricObservation{}, fmt.Errorf("scenario %q has no observation for pod %q", r.scenarioID, identity.Pod)
	}
	return StorageMetricObservation{
		ReadIOPS:                    obs.ReadIOPS,
		WriteIOPS:                   obs.WriteIOPS,
		ReadThroughputBPS:           obs.ReadThroughputBPS,
		WriteThroughputBPS:          obs.WriteThroughputBPS,
		QueueDepth:                  obs.QueueDepth,
		CacheHitRatio:               obs.CacheHitRatio,
		RWAmplification:             obs.RWAmplification,
		RereadDiscardRatio:          obs.RereadDiscardRatio,
		SmallFileRatio:              obs.SmallFileRatio,
		MetadataOps:                 obs.MetadataOps,
		TempSpacePeakBytes:          obs.TempSpacePeakBytes,
		DecompressionExpansionRatio: obs.DecompressionExpansionRatio,
		StorageWaitRatio:            obs.StorageWaitRatio,
		FsyncLatencyMS:              obs.FsyncLatencyMS,
		Source:                      "scenario:" + r.scenarioID,
		Quality:                     "estimated",
	}, nil
}
