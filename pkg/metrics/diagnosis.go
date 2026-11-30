// Package metrics는 실제 StorageSnapshot 증거로 원인 진단을 제공한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package metrics

import (
	"fmt"
	"os"

	"ai-storage-orchestrator/pkg/config"
	"ai-storage-orchestrator/pkg/types"
	"sigs.k8s.io/yaml"
)

// DiagnosisInput은 source adapter가 실제로 확인한 지역성과 stage 전송 증거다.
type DiagnosisInput struct {
	CurrentTier        string
	RecommendedTier    string
	DataLocalityLost   EvidenceBool
	StageTransferBytes types.MetricSample
}

// EvidenceBool은 bool 관측값의 source와 freshness를 보존한다.
type EvidenceBool struct {
	Value        *bool
	Availability string
	Stale        bool
	Source       string
}

// DiagnosisThresholds는 versioned 진단 규칙의 임계값이다.
// 코어 4종(tier/stage/storage_wait/fsync) 외 원인 metric 임계값은 값이 없으면 기본값을 적용한다(구 규칙 파일 호환).
type DiagnosisThresholds struct {
	Version                     string  `json:"version"`
	TierMismatchQueueDepth      float64 `json:"tier_mismatch_queue_depth"`
	StageTransferBytes          float64 `json:"stage_transfer_bytes"`
	StorageWaitRatio            float64 `json:"storage_wait_ratio"`
	FsyncLatencyMS              float64 `json:"fsync_latency_ms"`
	RWAmplification             float64 `json:"rw_amplification"`
	RereadDiscardRatio          float64 `json:"reread_discard_ratio"`
	SmallFileRatio              float64 `json:"small_file_ratio"`
	MetadataOps                 float64 `json:"metadata_ops"`
	TempSpacePeakBytes          float64 `json:"temp_space_peak_bytes"`
	DecompressionExpansionRatio float64 `json:"decompression_expansion_ratio"`
}

// LoadDiagnosisThresholds는 YAML 규칙 파일을 읽어 진단 임계값을 반환한다.
func LoadDiagnosisThresholds(path string) (DiagnosisThresholds, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return DiagnosisThresholds{}, fmt.Errorf("read diagnosis thresholds: %w", err)
	}
	var rules DiagnosisThresholds
	if err := yaml.Unmarshal(contents, &rules); err != nil {
		return DiagnosisThresholds{}, err
	}
	if rules.Version == "" || rules.TierMismatchQueueDepth <= 0 || rules.StageTransferBytes <= 0 || rules.StorageWaitRatio <= 0 || rules.FsyncLatencyMS <= 0 {
		return DiagnosisThresholds{}, fmt.Errorf("invalid diagnosis thresholds")
	}
	// 원인 metric 임계값이 규칙 파일에 없으면(구 파일 호환) 기본값을 적용한다.
	defaults := DefaultDiagnosisThresholds()
	if rules.RWAmplification <= 0 {
		rules.RWAmplification = defaults.RWAmplification
	}
	if rules.RereadDiscardRatio <= 0 {
		rules.RereadDiscardRatio = defaults.RereadDiscardRatio
	}
	if rules.SmallFileRatio <= 0 {
		rules.SmallFileRatio = defaults.SmallFileRatio
	}
	if rules.MetadataOps <= 0 {
		rules.MetadataOps = defaults.MetadataOps
	}
	if rules.TempSpacePeakBytes <= 0 {
		rules.TempSpacePeakBytes = defaults.TempSpacePeakBytes
	}
	if rules.DecompressionExpansionRatio <= 0 {
		rules.DecompressionExpansionRatio = defaults.DecompressionExpansionRatio
	}
	return rules, nil
}

// DefaultDiagnosisThresholds는 규칙 파일을 주입하지 않은 단위시험용 기본 규칙이다.
func DefaultDiagnosisThresholds() DiagnosisThresholds {
	return DiagnosisThresholds{
		Version: "diagnosis-rules-v1", TierMismatchQueueDepth: 10, StageTransferBytes: 1048576, StorageWaitRatio: 0.2, FsyncLatencyMS: 10,
		RWAmplification: 2, RereadDiscardRatio: 0.3, SmallFileRatio: 0.5, MetadataOps: 1000, TempSpacePeakBytes: 1073741824, DecompressionExpansionRatio: 3,
	}
}

// causeMatch는 primary 후보가 될 수 있는 원인(enum)과 reason code다.
type causeMatch struct {
	cause  string
	reason string
}

// Diagnose는 unavailable 또는 stale 값을 추정하지 않고 확인 가능한 원인만 반환한다.
// 8종 원인 metric 중 primary enum(§4.3)에 대응하는 원인은 primary 후보로, 나머지(reread/metadata/
// temp/decompression)는 secondary reason code로만 기록한다. primary는 우선순위(위→아래) 최상위 매칭이며
// 모든 매칭 reason은 SecondaryCauses에 담아 각 metric의 상태와 근거를 함께 출력한다(스펙 §7.5).
func Diagnose(snapshot *types.StorageSnapshotV1, input DiagnosisInput, configured ...DiagnosisThresholds) *types.Diagnosis {
	rules := DefaultDiagnosisThresholds()
	if len(configured) > 0 {
		rules = configured[0]
	}
	if snapshot == nil {
		return unknownDiagnosis()
	}
	var primary []causeMatch
	var reasons []string
	add := func(match causeMatch) {
		primary = append(primary, match)
		reasons = append(reasons, match.reason)
	}

	if availableBool(input.DataLocalityLost) && *input.DataLocalityLost.Value {
		add(causeMatch{"data-locality-loss", "DATA_REMOTE"})
	}
	if tiersDiffer(input.CurrentTier, input.RecommendedTier) && exceeds(snapshot.Metrics.QueueDepth, rules.TierMismatchQueueDepth) {
		add(causeMatch{"tier-mismatch", "TIER_UNFIT"})
	}
	if exceeds(input.StageTransferBytes, rules.StageTransferBytes) {
		add(causeMatch{"stage-transfer", "STAGE_TRANSFER_HIGH"})
	}
	if exceeds(snapshot.Metrics.StorageWaitRatio, rules.StorageWaitRatio) || exceeds(snapshot.Metrics.FsyncLatencyMS, rules.FsyncLatencyMS) {
		add(causeMatch{"io-congestion", "IO_CONGESTED"})
	}
	if exceeds(snapshot.Metrics.RWAmplification, rules.RWAmplification) {
		add(causeMatch{"rw-amplification", "RW_AMPLIFICATION_HIGH"})
	}
	if exceeds(snapshot.Metrics.SmallFileRatio, rules.SmallFileRatio) {
		add(causeMatch{"small-file", "SMALL_FILE_HIGH"})
	}
	// primary enum에 대응이 없는 보조 원인 metric은 reason code로만 기록한다(날조 없이 증거만).
	if exceeds(snapshot.Metrics.RereadDiscardRatio, rules.RereadDiscardRatio) {
		reasons = append(reasons, "REREAD_DISCARD_HIGH")
	}
	if exceeds(snapshot.Metrics.MetadataOps, rules.MetadataOps) {
		reasons = append(reasons, "METADATA_OPS_HIGH")
	}
	if exceeds(snapshot.Metrics.TempSpacePeakBytes, rules.TempSpacePeakBytes) {
		reasons = append(reasons, "TEMP_SPACE_HIGH")
	}
	if exceeds(snapshot.Metrics.DecompressionExpansionRatio, rules.DecompressionExpansionRatio) {
		reasons = append(reasons, "DECOMPRESSION_EXPANSION_HIGH")
	}

	if len(primary) == 0 {
		if len(reasons) == 0 {
			return unknownDiagnosis()
		}
		// 명명된 primary 원인은 없지만 보조 metric 증거가 있으면 unknown이되 근거는 남긴다.
		return &types.Diagnosis{PrimaryCause: "unknown", Confidence: 0, ReasonCode: reasons[0], SecondaryCauses: reasons}
	}
	return &types.Diagnosis{PrimaryCause: primary[0].cause, Confidence: 1, ReasonCode: primary[0].reason, SecondaryCauses: reasons}
}

func available(sample types.MetricSample) bool {
	return sample.Availability == "available" && !sample.Stale && sample.Value != nil
}
func exceeds(sample types.MetricSample, threshold float64) bool {
	return available(sample) && *sample.Value >= threshold
}
func availableBool(sample EvidenceBool) bool {
	return sample.Availability == "available" && !sample.Stale && sample.Value != nil && sample.Source != ""
}
func unknownDiagnosis() *types.Diagnosis {
	return &types.Diagnosis{PrimaryCause: "unknown", ReasonCode: "INSUFFICIENT_EVIDENCE", SecondaryCauses: []string{"INSUFFICIENT_EVIDENCE"}}
}

// tiersDiffer는 현재·추천 티어가 다른지다. v2.10 2티어 계약 정규화(L1·L2·storage-l*→NVME, L3·S3→HDD)로
// 같은 티어의 다른 표기는 같다고 본다. 어느 한쪽이 정규화 목록에 없으면 원문을 그대로 비교한다.
func tiersDiffer(current, recommended string) bool {
	if current == "" || recommended == "" {
		return false
	}
	c, r := config.NormalizeTier(current), config.NormalizeTier(recommended)
	if c != "" && r != "" {
		return c != r
	}
	return current != recommended
}
