// Package metrics는 StorageSnapshot 원인 진단을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package metrics

import (
	"ai-storage-orchestrator/pkg/types"
	"os"
	"testing"
)

func TestDiagnoseUsesOnlyAvailableEvidence(t *testing.T) {
	value := 10.0
	snapshot := &types.StorageSnapshotV1{Metrics: types.StorageSnapshotMetrics{QueueDepth: types.MetricSample{Value: &value, Availability: "available"}, StorageWaitRatio: types.MetricSample{Value: &value, Availability: "available"}}}
	lost := true
	transfer := 1048576.0
	cases := []struct {
		name, want string
		input      DiagnosisInput
	}{
		{"locality", "data-locality-loss", DiagnosisInput{DataLocalityLost: EvidenceBool{Value: &lost, Availability: "available", Source: "trace"}}},
		{"tier", "tier-mismatch", DiagnosisInput{CurrentTier: "HDD", RecommendedTier: "NVME"}},
		{"tier-legacy", "tier-mismatch", DiagnosisInput{CurrentTier: "L3", RecommendedTier: "storage-nvme"}},
		{"transfer", "stage-transfer", DiagnosisInput{StageTransferBytes: types.MetricSample{Value: &transfer, Availability: "available", Source: "trace"}}},
		{"congestion", "io-congestion", DiagnosisInput{}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			result := Diagnose(snapshot, test.input)
			if result == nil || result.PrimaryCause != test.want {
				t.Fatalf("got %#v, want %s", result, test.want)
			}
		})
	}
	snapshot.Metrics.StorageWaitRatio.Stale = true
	snapshot.Metrics.QueueDepth = types.MetricSample{Availability: "unavailable"}
	if result := Diagnose(snapshot, DiagnosisInput{}); result.PrimaryCause != "unknown" || result.ReasonCode != "INSUFFICIENT_EVIDENCE" {
		t.Fatalf("stale/unavailable must return insufficient evidence: %#v", result)
	}
}

func availSample(v float64) types.MetricSample {
	return types.MetricSample{Value: &v, Availability: "available", Quality: "measured", Source: "io-probe"}
}

func reasonsContain(reasons []string, want string) bool {
	for _, r := range reasons {
		if r == want {
			return true
		}
	}
	return false
}

// TestDiagnoseRWAmplification는 rw_amplification이 임계값을 넘으면 rw-amplification 원인으로 판정함을 검증한다.
func TestDiagnoseRWAmplification(t *testing.T) {
	snapshot := &types.StorageSnapshotV1{Metrics: types.StorageSnapshotMetrics{RWAmplification: availSample(3)}}
	result := Diagnose(snapshot, DiagnosisInput{})
	if result.PrimaryCause != "rw-amplification" || result.ReasonCode != "RW_AMPLIFICATION_HIGH" {
		t.Fatalf("got %#v", result)
	}
}

// TestDiagnoseSmallFile는 small_file_ratio가 임계값을 넘으면 small-file 원인으로 판정함을 검증한다.
func TestDiagnoseSmallFile(t *testing.T) {
	snapshot := &types.StorageSnapshotV1{Metrics: types.StorageSnapshotMetrics{SmallFileRatio: availSample(0.8)}}
	result := Diagnose(snapshot, DiagnosisInput{})
	if result.PrimaryCause != "small-file" || result.ReasonCode != "SMALL_FILE_HIGH" {
		t.Fatalf("got %#v", result)
	}
}

// TestDiagnoseSecondaryReasonCodes는 나머지 원인 metric들이 secondary reason으로 함께 기록됨을 검증한다.
func TestDiagnoseSecondaryReasonCodes(t *testing.T) {
	snapshot := &types.StorageSnapshotV1{Metrics: types.StorageSnapshotMetrics{
		StorageWaitRatio:            availSample(0.5),
		MetadataOps:                 availSample(5000),
		RereadDiscardRatio:          availSample(0.6),
		TempSpacePeakBytes:          availSample(2147483648),
		DecompressionExpansionRatio: availSample(5),
	}}
	result := Diagnose(snapshot, DiagnosisInput{})
	if result.PrimaryCause != "io-congestion" {
		t.Fatalf("primary = %#v", result)
	}
	for _, want := range []string{"IO_CONGESTED", "METADATA_OPS_HIGH", "REREAD_DISCARD_HIGH", "TEMP_SPACE_HIGH", "DECOMPRESSION_EXPANSION_HIGH"} {
		if !reasonsContain(result.SecondaryCauses, want) {
			t.Fatalf("missing secondary reason %s in %#v", want, result.SecondaryCauses)
		}
	}
}

// TestDiagnoseDoesNotFabricateMissingCauseMetric는 unavailable 원인 metric은 판정에 쓰이지 않음을 검증한다.
func TestDiagnoseDoesNotFabricateMissingCauseMetric(t *testing.T) {
	snapshot := &types.StorageSnapshotV1{Metrics: types.StorageSnapshotMetrics{RWAmplification: types.MetricSample{Availability: "unavailable", Quality: "missing"}}}
	result := Diagnose(snapshot, DiagnosisInput{})
	if result.PrimaryCause != "unknown" || reasonsContain(result.SecondaryCauses, "RW_AMPLIFICATION_HIGH") {
		t.Fatalf("missing metric must not trigger: %#v", result)
	}
}

func TestDiagnosisThresholdsLoadedFromYAMLChangeDecision(t *testing.T) {
	path := t.TempDir() + "/rules.yaml"
	if err := os.WriteFile(path, []byte("version: custom\ntier_mismatch_queue_depth: 20\nstage_transfer_bytes: 100\nstorage_wait_ratio: 0.9\nfsync_latency_ms: 50\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rules, err := LoadDiagnosisThresholds(path)
	if err != nil {
		t.Fatal(err)
	}
	queue := 10.0
	snapshot := &types.StorageSnapshotV1{Metrics: types.StorageSnapshotMetrics{QueueDepth: types.MetricSample{Value: &queue, Availability: "available", Source: "test"}}}
	result := Diagnose(snapshot, DiagnosisInput{CurrentTier: "HDD", RecommendedTier: "NVME"}, rules)
	if result.PrimaryCause != "unknown" {
		t.Fatalf("custom threshold must prevent diagnosis: %#v", result)
	}
}

// TestDiagnoseTierMismatchUsesTwoTierNormalization는 2티어 계약에서 같은 티어의 다른 표기(L1·L2·NVME)를
// 불일치로 보지 않음을 검증한다.
func TestDiagnoseTierMismatchUsesTwoTierNormalization(t *testing.T) {
	queue := 10.0
	snapshot := &types.StorageSnapshotV1{Metrics: types.StorageSnapshotMetrics{QueueDepth: types.MetricSample{Value: &queue, Availability: "available", Source: "test"}}}
	for _, in := range []DiagnosisInput{{CurrentTier: "L2", RecommendedTier: "L1"}, {CurrentTier: "storage-nvme", RecommendedTier: "NVME"}, {CurrentTier: "S3", RecommendedTier: "HDD"}} {
		if r := Diagnose(snapshot, in); reasonsContain(r.SecondaryCauses, "TIER_UNFIT") || r.PrimaryCause == "tier-mismatch" {
			t.Fatalf("%+v must not be a tier mismatch: %#v", in, r)
		}
	}
}
