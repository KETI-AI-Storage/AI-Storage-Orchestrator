// Package types는 MatchResult 공통 계약 모델을 정의한다.
//
// Author: 미정 <미정>
// Created: 2026-09-02
package types

const MatchResultAPIVersionV1 = "match.apollo.keti/v1"

// MatchResultV1은 후보 Node와 storage tier의 독립 component 점수 결과다.
type MatchResultV1 struct {
	APIVersion      string           `json:"api_version"`
	MatchResultID   string           `json:"match_result_id"`
	Revision        int64            `json:"revision"`
	TraceID         string           `json:"trace_id"`
	ContextID       string           `json:"context_id"`
	ContextRevision int64            `json:"context_revision"`
	RecommendedNode string           `json:"recommended_node"`
	RecommendedTier string           `json:"recommended_tier"`
	Candidates      []MatchCandidate `json:"candidates"`
	Evidence        []string         `json:"evidence"`
	// Profile·ProfileReason은 P7 진단으로 자동 선택한 가중치 프로필과 사유다(v2.9).
	Profile       string `json:"profile,omitempty"`
	ProfileReason string `json:"profile_reason,omitempty"`
}

// MatchCandidate는 한 Node의 독립 점수와 최종 점수를 표현한다.
// Eligible은 PVC/StorageClass hard constraint(요구 tier 접근성)를 만족하는지다(스펙 §8.5).
// hard constraint 위반 후보도 점수는 계산하되 eligible=false로 추천에서 제외한다.
type MatchCandidate struct {
	Node       string          `json:"node"`
	Eligible   bool            `json:"eligible"`
	FinalScore *float64        `json:"final_score"`
	Components MatchComponents `json:"components"`
	Evidence   []string        `json:"evidence"`
}

// MatchComponents는 스펙 §8.3의 네 component와 v2.9 규격 Score 대응 component(선택)를 보존한다.
// JSON 키는 v1 호환으로 유지하고, 규격 Score 이름은 각 component의 spec_score로 표기한다.
type MatchComponents struct {
	TierFit       MatchComponent  `json:"tier_fit"`
	Headroom      MatchComponent  `json:"headroom"`
	Congestion    MatchComponent  `json:"congestion"`
	MoveCost      MatchComponent  `json:"move_cost"`
	DataLocality  *MatchComponent `json:"data_locality,omitempty"`
	IOPattern     *MatchComponent `json:"io_pattern,omitempty"`
	PipelineStage *MatchComponent `json:"pipeline_stage,omitempty"`
}

// MatchComponent는 점수 불가 상태를 nil score로 명시한다.
// Availability는 "available"(실측)/"unavailable"(입력 없음, 점수 산정에서 제외) 중 하나다.
// ("degraded"는 v1 호환 enum으로만 남아 있고 v2.9 엔진은 내지 않는다.)
// Score는 적합도(높을수록 좋음)이고, 비용성 지표의 원시값(혼잡도·이동비용)은 Raw에 따로 둔다.
type MatchComponent struct {
	Score        *float64           `json:"score"`
	Availability string             `json:"availability"`
	Weight       float64            `json:"weight"`
	Evidence     []string           `json:"evidence"`
	SpecScore    string             `json:"spec_score,omitempty"`
	Raw          *float64           `json:"raw,omitempty"`
	Inputs       map[string]float64 `json:"inputs,omitempty"`
}
