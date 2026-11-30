// Package operatorfacade는 Migration 전후 효과 판정 규칙을 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-08
package operatorfacade

import (
	"fmt"
	"os"

	"ai-storage-orchestrator/pkg/types"
	"sigs.k8s.io/yaml"
)

// EffectRules는 versioned Migration 효과 판정 임계값이다.
type EffectRules struct {
	Version                    string  `json:"version"`
	ImprovedThroughputRatioMin float64 `json:"improved_throughput_ratio_min"`
	DegradedThroughputRatioMax float64 `json:"degraded_throughput_ratio_max"`
	// v2.12: CPU/MEMORY 원인 판정 — 소스 노드 해소 최소 %p, 워크로드 진행 악화 기준(음수 비율),
	// 처리량 판정에 쓰는 스냅샷 전체 구간 최소 길이(초). 0 이면 기본값(10, -0.10, 50).
	ReliefMinPoints          float64 `json:"relief_min_points,omitempty"`
	ProgressDegradedRatioMax float64 `json:"progress_degraded_ratio_max,omitempty"`
	FullWindowMinSeconds     float64 `json:"full_window_min_seconds,omitempty"`
}

// LoadEffectRules는 YAML 파일에서 효과 판정 규칙을 읽는다.
func LoadEffectRules(path string) (EffectRules, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return EffectRules{}, fmt.Errorf("read effect rules: %w", err)
	}
	var rules EffectRules
	if err := yaml.Unmarshal(contents, &rules); err != nil {
		return EffectRules{}, fmt.Errorf("decode effect rules: %w", err)
	}
	if rules.Version == "" || rules.ImprovedThroughputRatioMin <= 0 || rules.DegradedThroughputRatioMax >= 0 {
		return EffectRules{}, fmt.Errorf("invalid effect rules")
	}
	return rules, nil
}

func classifyEffect(before, after *types.StorageSnapshotV1, rules EffectRules) types.ActionEffect {
	beforeValue, beforeOK := snapshotThroughput(before)
	afterValue, afterOK := snapshotThroughput(after)
	unknown := types.ActionEffect{Classification: "UNKNOWN"}
	if beforeOK {
		unknown.BeforeThroughputBPS = &beforeValue
	}
	if afterOK {
		unknown.AfterThroughputBPS = &afterValue
	}
	switch {
	case rules.Version == "":
		unknown.Reason = "효과 판정 규칙 미설정"
		return unknown
	case !beforeOK:
		unknown.Reason = "before 스냅샷 처리량(read/write_throughput_bps) 미측정"
		return unknown
	case !afterOK:
		unknown.Reason = "after 스냅샷 처리량(read/write_throughput_bps) 미측정"
		return unknown
	case beforeValue == 0:
		unknown.Reason = "before 처리량 0으로 변화율 정의 불가"
		return unknown
	}
	delta := (afterValue - beforeValue) / beforeValue
	classification := "NO_EFFECT"
	if delta >= rules.ImprovedThroughputRatioMin {
		classification = "IMPROVED"
	}
	if delta <= rules.DegradedThroughputRatioMax {
		classification = "DEGRADED"
	}
	return types.ActionEffect{Classification: classification, ThroughputDeltaRatio: &delta, BeforeThroughputBPS: &beforeValue, AfterThroughputBPS: &afterValue,
		Source: "snapshot read_throughput_bps+write_throughput_bps (" + before.Metrics.ReadThroughputBPS.Source + ")"}
}

func snapshotThroughput(snapshot *types.StorageSnapshotV1) (float64, bool) {
	if snapshot == nil {
		return 0, false
	}
	read := snapshot.Metrics.ReadThroughputBPS
	write := snapshot.Metrics.WriteThroughputBPS
	if !metricUsable(read) || !metricUsable(write) {
		return 0, false
	}
	return *read.Value + *write.Value, true
}

func metricUsable(sample types.MetricSample) bool {
	return sample.Availability == "available" && !sample.Stale && sample.Value != nil
}
