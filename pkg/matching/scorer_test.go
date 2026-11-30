// Package matching은 실측 입력 기반 4-component scoring을 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package matching

import (
	"encoding/json"
	"testing"

	"ai-storage-orchestrator/pkg/types"
)

// 실측 headroom이 클수록 점수가 높고, congestion이 클수록 (100-congestion)으로 감점되는지 검증.
func TestScoreRealComponentsFromMeasuredInputs(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	snap := &types.StorageSnapshotV1{Metrics: types.StorageSnapshotMetrics{
		QueueDepth:       types.MetricSample{Value: f(4), Availability: "available"},
		StorageWaitRatio: types.MetricSample{Value: f(0.1), Availability: "available"},
	}}
	in := Input{
		Context:      &types.ContextEnvelopeV1{TraceID: "t", ContextID: "c", Revision: 1},
		Snapshot:     snap,
		RequiredTier: "NVME",
		Nodes:        []NodeCapability{{Node: "roomy", Tiers: []string{"NVME"}}, {Node: "tight", Tiers: []string{"NVME"}}},
		NodeResources: []NodeResource{
			{Node: "roomy", AllocatableCPU: 10, RequestedCPU: 1, AllocatableMemMi: 10000, RequestedMemMi: 1000},
			{Node: "tight", AllocatableCPU: 10, RequestedCPU: 9, AllocatableMemMi: 10000, RequestedMemMi: 9000},
		},
		MoveBytes: 0, NetworkBps: 1e9,
	}
	res := Engine{Weights: map[string]float64{"tier_fit": .25, "headroom": .25, "congestion": .25, "move_cost": .25}}.Score(in)
	if res.RecommendedNode != "roomy" {
		t.Fatalf("expected roomy (more headroom), got %s (%+v)", res.RecommendedNode, res.Candidates)
	}
	if res.TraceID != "t" {
		t.Fatalf("trace not propagated: %s", res.TraceID)
	}
}

// congestion 입력이 없으면 그 component는 unavailable로 두고 점수 산정에서 제외한다(고정 50 대체 금지, v2.9).
// 후보는 제거되지 않고 나머지 측정 component의 가중 평균으로 점수가 나온다.
func TestScoreMissingCongestionIsUnavailableAndExcluded(t *testing.T) {
	in := Input{
		Context:       &types.ContextEnvelopeV1{TraceID: "t", ContextID: "c"},
		Snapshot:      &types.StorageSnapshotV1{}, // queue/wait 없음 → congestion missing
		RequiredTier: "NVME",
		Nodes:         []NodeCapability{{Node: "n1", Tiers: []string{"NVME"}}},
		NodeResources: []NodeResource{{Node: "n1", AllocatableCPU: 10, RequestedCPU: 5, AllocatableMemMi: 1000, RequestedMemMi: 500}},
		NetworkBps:    1e9,
	}
	res := Engine{}.Score(in)
	if len(res.Candidates) != 1 || res.Candidates[0].FinalScore == nil {
		t.Fatalf("candidate must keep a score from measured components: %+v", res.Candidates)
	}
	c := res.Candidates[0].Components.Congestion
	if c.Availability != "unavailable" || c.Score != nil {
		t.Fatalf("congestion should be unavailable with nil score, got %+v", c)
	}
}

// TestScoreEvidenceIsNeverNilOnMarshal은 Score() 결과를 실제로 JSON 직렬화했을 때 top-level과
// candidate 각각의 evidence가 null이 아닌 배열로 나오는지 검증한다.
// schema.json(apollo/common/contracts/match/v1)은 evidence를 required + non-nullable array로
// 강제하므로, Go 쪽에서 nil 슬라이스([]string(nil))를 그대로 두면 "null"로 직렬화되어
// 실 계약 검증에 실패한다(Task 4가 이 결과를 그대로 검증/영속화하므로 회귀를 막는다).
func TestScoreEvidenceIsNeverNilOnMarshal(t *testing.T) {
	in := Input{
		Context:       &types.ContextEnvelopeV1{TraceID: "t", ContextID: "c", Revision: 1},
		Snapshot:      &types.StorageSnapshotV1{},
		RequiredTier: "NVME",
		Nodes:         []NodeCapability{{Node: "n1", Tiers: []string{"NVME"}}},
		NodeResources: []NodeResource{{Node: "n1", AllocatableCPU: 10, RequestedCPU: 5, AllocatableMemMi: 1000, RequestedMemMi: 500}},
		NetworkBps:    1e9,
	}
	res := Engine{}.Score(in)
	if len(res.Evidence) == 0 {
		t.Fatalf("top-level Evidence must be a non-empty narrative array, got %#v", res.Evidence)
	}
	if len(res.Candidates) == 0 {
		t.Fatalf("expected at least one candidate")
	}
	for _, cand := range res.Candidates {
		if cand.Evidence == nil {
			t.Fatalf("candidate %s Evidence must not be nil", cand.Node)
		}
	}

	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var decoded struct {
		Evidence   []string `json:"evidence"`
		Candidates []struct {
			Node     string   `json:"node"`
			Evidence []string `json:"evidence"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	if decoded.Evidence == nil {
		t.Fatalf("marshaled top-level evidence is null, want array: %s", raw)
	}
	if len(decoded.Candidates) == 0 {
		t.Fatalf("marshaled candidates missing: %s", raw)
	}
	for _, cand := range decoded.Candidates {
		if cand.Evidence == nil {
			t.Fatalf("marshaled candidate %s evidence is null, want array: %s", cand.Node, raw)
		}
	}
}

// TestScoreHardTierConstraintMarksIneligible는 요구 tier를 제공하지 못하는 노드를 eligible=false로 표시하고
// 추천에서 제외함을 검증한다(스펙 §8.5 hard constraint).
func TestScoreHardTierConstraintMarksIneligible(t *testing.T) {
	in := Input{
		Context:       &types.ContextEnvelopeV1{TraceID: "t", ContextID: "c", Revision: 1},
		Snapshot:      &types.StorageSnapshotV1{},
		RequiredTier: "NVME",
		Nodes:         []NodeCapability{{Node: "only-l3", Tiers: []string{"HDD"}}},
		NodeResources: []NodeResource{{Node: "only-l3", AllocatableCPU: 10, RequestedCPU: 0, AllocatableMemMi: 1000, RequestedMemMi: 0}},
		NetworkBps:    1e9,
	}
	res := Engine{}.Score(in)
	if len(res.Candidates) != 1 || res.Candidates[0].Eligible {
		t.Fatalf("node below required tier must be ineligible: %+v", res.Candidates)
	}
	if res.RecommendedNode != "" {
		t.Fatalf("no eligible candidate must yield empty recommendation, got %q", res.RecommendedNode)
	}
}

// TestScoreRecommendsEligibleOverHigherScoringIneligible는 점수가 더 높아도 hard constraint 위반 후보 대신
// eligible 후보를 추천함을 검증한다.
func TestScoreRecommendsEligibleOverHigherScoringIneligible(t *testing.T) {
	in := Input{
		Context:      &types.ContextEnvelopeV1{TraceID: "t", ContextID: "c", Revision: 1},
		Snapshot:     &types.StorageSnapshotV1{},
		RequiredTier: "NVME",
		Nodes: []NodeCapability{
			{Node: "eligible-tight", Tiers: []string{"NVME"}},
			{Node: "ineligible-roomy", Tiers: []string{"HDD"}},
		},
		NodeResources: []NodeResource{
			{Node: "eligible-tight", AllocatableCPU: 10, RequestedCPU: 10, AllocatableMemMi: 1000, RequestedMemMi: 1000},
			{Node: "ineligible-roomy", AllocatableCPU: 10, RequestedCPU: 0, AllocatableMemMi: 1000, RequestedMemMi: 0},
		},
		NetworkBps: 1e9,
	}
	res := Engine{}.Score(in)
	if res.RecommendedNode != "eligible-tight" {
		t.Fatalf("must recommend eligible node despite lower score, got %q (%+v)", res.RecommendedNode, res.Candidates)
	}
	for _, cand := range res.Candidates {
		if cand.Node == "ineligible-roomy" && cand.Eligible {
			t.Fatalf("L3-only node must be ineligible for L1 requirement")
		}
	}
}

// TestScoreNoRequiredTierAllEligible는 요구 tier가 없으면 hard constraint가 없어 후보가 eligible임을 검증한다.
func TestScoreNoRequiredTierAllEligible(t *testing.T) {
	in := Input{
		Context:       &types.ContextEnvelopeV1{TraceID: "t", ContextID: "c", Revision: 1},
		Snapshot:      &types.StorageSnapshotV1{},
		RequiredTier:  "",
		Nodes:         []NodeCapability{{Node: "n1", Tiers: []string{"HDD"}}},
		NodeResources: []NodeResource{{Node: "n1", AllocatableCPU: 10, RequestedCPU: 1, AllocatableMemMi: 1000, RequestedMemMi: 100}},
		NetworkBps:    1e9,
	}
	res := Engine{}.Score(in)
	if len(res.Candidates) != 1 || !res.Candidates[0].Eligible {
		t.Fatalf("no required tier → candidate must be eligible: %+v", res.Candidates)
	}
}

// TestTierRankTwoTierWithoutMapping는 매핑 없이도 2티어 정규 값(NVME/HDD)과 레거시 이름을 같은 순위로 비교함을 검증한다.
func TestTierRankTwoTierWithoutMapping(t *testing.T) {
	for _, v := range []string{"NVME", "nvme", "L1", "L2", "storage-nvme", "storage-l2"} {
		if r := tierRank(v, nil); r != 0 {
			t.Errorf("tierRank(%q) = %d, want 0", v, r)
		}
	}
	for _, v := range []string{"HDD", "L3", "S3", "storage-hdd", "archive"} {
		if r := tierRank(v, nil); r != 1 {
			t.Errorf("tierRank(%q) = %d, want 1", v, r)
		}
	}
	for _, v := range []string{"", "quantum"} {
		if r := tierRank(v, nil); r != -1 {
			t.Errorf("tierRank(%q) = %d, want -1 (판정 불가)", v, r)
		}
	}
	in := Input{RequiredTier: "NVME", Nodes: []NodeCapability{{Node: "nvme", Tiers: []string{"NVME"}}, {Node: "hdd", Tiers: []string{"HDD"}}}}
	res := Engine{Weights: map[string]float64{"tier_fit": 1}}.Score(in)
	for _, c := range res.Candidates {
		if (c.Node == "nvme") != c.Eligible {
			t.Fatalf("NVME requirement: %s eligible=%v", c.Node, c.Eligible)
		}
	}
}
