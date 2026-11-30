// Package matching은 StorageSnapshot과 실측 노드 자원 기반 후보 Node 점수를 계산한다.
//
// v2.9: 7 component(tier_fit/headroom/congestion/move_cost + data_locality/io_pattern/pipeline_stage).
// 입력이 없는 component는 unavailable(score=nil)로 두고 점수 산정에서 제외한다(고정 50 대체 없음).
// 최종 점수 = available component의 가중 평균(가중치는 available 합으로 정규화).
//
// Author: 미정 <미정>
// Created: 2026-09-02
package matching

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"ai-storage-orchestrator/pkg/config"
	"ai-storage-orchestrator/pkg/tier"
	"ai-storage-orchestrator/pkg/types"
)

// 규격 Score 대응(spec_score). 규격의 4개 Score와 그 외 보조 항을 구분해 표기한다.
const (
	SpecStorageTier       = "Storage Tier Aware Score"
	SpecIOPattern         = "I/O Pattern Based Score"
	SpecDataLocality      = "Data Locality Aware Score"
	SpecPipelineStage     = "Pipeline Stage Aware Score"
	SpecCongestionPenalty = "혼잡 노드·볼륨 감점(규격 ④ 동작, Score 외 보조)"
	SpecResourceFit       = "자원 여유(K8s NodeResourcesFit 계열, Score 외 보조)"
	SpecMoveCost          = "이동 비용(Migration Operator 후보 판단, Score 외 보조)"
)

// ComponentNames는 component 키 순서다.
var ComponentNames = []string{"tier_fit", "headroom", "congestion", "move_cost", "data_locality", "io_pattern", "pipeline_stage"}

// NodeCapability는 후보 Node의 사용 가능한 storage tier를 표현한다.
type NodeCapability struct {
	Node  string
	Tiers []string
}

// NodeResource는 headroom 계산에 쓰이는 실측 노드 자원(allocatable/requested)이다.
type NodeResource struct {
	Node             string
	AllocatableCPU   float64
	RequestedCPU     float64
	AllocatableMemMi float64
	RequestedMemMi   float64
}

// NodeCongestion은 후보 노드에서 관측한 혼잡 지표다(그 노드의 스냅샷 출처).
type NodeCongestion struct {
	QueueDepth *float64 // 디바이스 평균 대기열 깊이
	WaitRatio  *float64 // I/O 대기 시간 비율
	Source     string
}

// Input은 Context, Snapshot, Node capability, 실측 자원, 이동 비용 입력을 묶은 scoring 입력이다.
type Input struct {
	params   ScoringParams // Engine.Score가 채운다
	Context  *types.ContextEnvelopeV1
	Snapshot *types.StorageSnapshotV1
	Nodes    []NodeCapability
	// RequiredTier는 워크로드 요구 티어(NVME/HDD, 레거시 L1~S3, 또는 Tier1/Tier2)다.
	RequiredTier string
	// TierMapping이 있으면 요구·후보 티어를 실증 2티어 풀로 판정해 비교한다(없으면 NVME/HDD 정규화 순위).
	TierMapping *tier.Mapping
	// NodeResources는 후보 Node별 실측 CPU/Memory allocatable-requested 값이다.
	NodeResources []NodeResource
	// NodeCongestion은 후보 노드별 혼잡 관측값이다. 없으면 Snapshot의 노드가 후보일 때만 그 스냅샷을 쓴다.
	NodeCongestion map[string]NodeCongestion
	// MoveBytes/NetworkBps는 이동 비용(move_cost) 계산에 쓰이는 실측값이다.
	MoveBytes  float64
	NetworkBps float64
	// StorageNodeID/StorageRackID는 볼륨 저장 위치다(비면 data_locality unavailable).
	StorageNodeID, StorageRackID string
	StorageReason                string
	// NodeRacks는 후보 노드의 랙이다.
	NodeRacks map[string]string
	// IOType은 P7 분류(random_small/write_sync/sequential_large)다.
	IOType string
	// PrevStageNode는 이전 단계 실행 노드다(비면 pipeline_stage unavailable).
	PrevStageNode, PrevStageReason string
	// Profile·ProfileReason은 결과에 기록할 가중치 프로필과 선택 사유다.
	Profile, ProfileReason string
}

// Engine은 독립 component를 계산하고 완전한 후보만 추천한다.
type Engine struct {
	Weights map[string]float64
	// Params는 점수 산식 파라미터(설정 파일 scoring 블록). 비어 있으면 DefaultScoringParams(출처 builtin 표기).
	Params ScoringParams
}

// ScoringParams는 component 점수 산식의 파라미터다(configs/match-weights-v1.yaml scoring 블록).
type ScoringParams struct {
	TierStepPerLevel      float64 `json:"tier_step_per_level"`      // 요구 티어보다 한 단계 낮을 때 감점(다단 티어)
	QueueDepthSaturation  float64 `json:"queue_depth_saturation"`   // 혼잡도 100%로 보는 디바이스 대기열 깊이
	MoveCostBudgetSeconds float64 `json:"move_cost_budget_seconds"` // 이동 비용 100%로 보는 이동 시간
	SameRackScore         float64 `json:"same_rack_score"`          // 같은 랙(다른 노드)일 때 data_locality·pipeline_stage 점수
	Source                string  `json:"-"`
}

// DefaultScoringParams는 설정 파일을 읽지 못할 때 쓰는 값이다(출처를 builtin으로 남김). 정본은 설정 파일이다.
func DefaultScoringParams() ScoringParams {
	return ScoringParams{TierStepPerLevel: 25, QueueDepthSaturation: 64, MoveCostBudgetSeconds: 30, SameRackScore: 60, Source: "builtin(설정 파일 scoring 블록 없음)"}
}

func (e Engine) params() ScoringParams {
	if e.Params.QueueDepthSaturation > 0 && e.Params.MoveCostBudgetSeconds > 0 && e.Params.SameRackScore > 0 && e.Params.TierStepPerLevel > 0 {
		return e.Params
	}
	return DefaultScoringParams()
}

// LoadScoringParams는 가중치 파일의 scoring 블록을 읽는다. 블록이 없거나 값이 0 이하면 에러.
func LoadScoringParams(path string) (ScoringParams, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return ScoringParams{}, fmt.Errorf("read match weights %s: %w", path, err)
	}
	var doc weightProfileDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return ScoringParams{}, fmt.Errorf("parse match weights %s: %w", path, err)
	}
	p := doc.Scoring
	if p.QueueDepthSaturation <= 0 || p.MoveCostBudgetSeconds <= 0 || p.SameRackScore <= 0 || p.TierStepPerLevel <= 0 {
		return ScoringParams{}, fmt.Errorf("match weights %s: scoring.{tier_step_per_level,queue_depth_saturation,move_cost_budget_seconds,same_rack_score} must be > 0", path)
	}
	p.Source = path
	return p, nil
}

// ScoringParamsOrDefault는 LoadScoringParams 실패 시 경고를 남기고 DefaultScoringParams를 쓴다.
func ScoringParamsOrDefault(path string) ScoringParams {
	p, err := LoadScoringParams(path)
	if err != nil {
		log.Printf("[P3] WARNING: %v — using builtin scoring params", err)
		return DefaultScoringParams()
	}
	return p
}

// DefaultWeightsPath는 이미지에 포함된 weight-profile 파일의 절대경로다(Dockerfile: COPY configs/ /configs/).
// 상대경로는 컨테이너 CWD(/root, 비루트 사용자 접근 불가)에서 읽기에 실패해 균등 0.25로 조용히 대체됐다.
const DefaultWeightsPath = "/configs/match-weights-v1.yaml"
const defaultWeightsProfile = "default"

// WeightsPath는 MATCH_WEIGHTS_PATH(설정 시) 또는 DefaultWeightsPath를 반환한다.
func WeightsPath() string {
	if p := strings.TrimSpace(os.Getenv("MATCH_WEIGHTS_PATH")); p != "" {
		return p
	}
	return DefaultWeightsPath
}

func ptr(v float64) *float64 { return &v }

// Score는 각 후보의 component를 실측값으로 계산하고 추천 Node와 tier를 반환한다.
func (e Engine) Score(input Input) *types.MatchResultV1 {
	w := e.weights()
	input.params = e.params()
	// Evidence는 schema.json에서 non-nullable array로 요구되므로 nil이 아닌 빈 슬라이스로 시작한다.
	res := &types.MatchResultV1{APIVersion: types.MatchResultAPIVersionV1, Revision: 1, Evidence: []string{}, Profile: input.Profile, ProfileReason: input.ProfileReason}
	if input.Context != nil {
		res.TraceID, res.ContextID, res.ContextRevision = input.Context.TraceID, input.Context.ContextID, input.Context.Revision
	}
	snapID := ""
	if input.Snapshot != nil {
		snapID = input.Snapshot.SnapshotID
	}
	res.MatchResultID = matchID(snapID, res.ContextID)
	resByNode := map[string]NodeResource{}
	for _, nr := range input.NodeResources {
		resByNode[nr.Node] = nr
	}
	for _, node := range input.Nodes {
		dl := dataLocality(node.Node, input, w["data_locality"])
		io := ioPattern(node, input, w["io_pattern"])
		ps := pipelineStage(node.Node, input, w["pipeline_stage"])
		comps := types.MatchComponents{
			TierFit:       tierFit(node, input, w["tier_fit"]),
			Headroom:      headroom(resByNode[node.Node], w["headroom"]),
			Congestion:    congestion(node.Node, input, w["congestion"]),
			MoveCost:      moveCost(input.MoveBytes, input.NetworkBps, w["move_cost"], input.params),
			DataLocality:  &dl,
			IOPattern:     &io,
			PipelineStage: &ps,
		}
		// Evidence는 candidate 마다 non-nil이어야 하므로(schema.json required array) 항상 채운다.
		cand := types.MatchCandidate{Node: node.Node, Components: comps, Evidence: []string{"independent component scoring"}}
		eligible, why := meetsRequiredTier(node, input)
		cand.Eligible = eligible
		if why != "" {
			cand.Evidence = append(cand.Evidence, why)
		}
		final, excluded := finalScore(comps)
		cand.FinalScore = final
		if len(excluded) > 0 {
			cand.Evidence = append(cand.Evidence, "excluded (unavailable): "+strings.Join(excluded, ","))
		}
		if cand.FinalScore == nil {
			cand.Evidence = append(cand.Evidence, "no measured component")
		}
		res.Candidates = append(res.Candidates, cand)
	}
	// eligible 후보를 우선, 그다음 점수 내림차순으로 정렬한다(hard constraint 위반은 점수와 무관하게 후순위).
	sort.SliceStable(res.Candidates, func(i, j int) bool {
		if res.Candidates[i].Eligible != res.Candidates[j].Eligible {
			return res.Candidates[i].Eligible
		}
		return score0(res.Candidates[i].FinalScore) > score0(res.Candidates[j].FinalScore)
	})
	if len(res.Candidates) > 0 && res.Candidates[0].Eligible && res.Candidates[0].FinalScore != nil {
		res.RecommendedNode = res.Candidates[0].Node
		res.RecommendedTier = input.RequiredTier
		res.Evidence = append(res.Evidence, "highest eligible candidate selected")
	} else {
		res.Evidence = append(res.Evidence, "no recommendation: no eligible candidate with a measured score (NO_ELIGIBLE_CANDIDATE)")
	}
	return res
}

// tierRank는 비교용 순위다(작을수록 상위). mapping이 있으면 실증 2티어(Tier1=0, Tier2=1)로 판정한다
// (레거시 L1~S3·storage-l*는 매핑 aliases로 NVME/HDD가 된다). mapping이 없으면 2티어 계약 정규화
// (NVME=0, HDD=1)로 비교한다. 순위 불명이면 -1.
func tierRank(t string, m *tier.Mapping) int {
	v := strings.TrimSpace(t)
	if v == "" {
		return -1
	}
	if m != nil {
		if _, tr, _, err := m.ForWrite(v); err == nil {
			switch tr {
			case tier.Tier1:
				return 0
			case tier.Tier2:
				return 1
			}
		}
		return -1
	}
	switch config.NormalizeTier(v) {
	case config.TierNVME:
		return 0
	case config.TierHDD:
		return 1
	default:
		return -1
	}
}

func bestRank(node NodeCapability, m *tier.Mapping) int {
	best := -1
	for _, t := range node.Tiers {
		if r := tierRank(t, m); r >= 0 && (best < 0 || r < best) {
			best = r
		}
	}
	return best
}

// meetsRequiredTier는 hard constraint다. 요구 티어가 없거나 후보 티어 정보가 없으면 평가하지 않는다(eligible).
func meetsRequiredTier(node NodeCapability, in Input) (bool, string) {
	req := tierRank(in.RequiredTier, in.TierMapping)
	if req < 0 {
		return true, ""
	}
	best := bestRank(node, in.TierMapping)
	if best < 0 {
		return true, "hard constraint not evaluated: node tier unknown"
	}
	if best <= req {
		return true, ""
	}
	return false, "hard constraint violation: node does not provide required tier " + in.RequiredTier
}

// score0은 정렬용으로 nil FinalScore를 최하위(-1)로 취급한다.
func score0(p *float64) float64 {
	if p == nil {
		return -1
	}
	return *p
}

// weights는 e.Weights가 지정한 키만 override하고 나머지는 기본 profile(WeightsPath()의 "default")에서 가져온다.
func (e Engine) weights() map[string]float64 {
	defaults := LoadWeightProfile(WeightsPath(), defaultWeightsProfile)
	if len(e.Weights) > 0 {
		// 명시 가중치에 없는 component는 0(점수 미반영)으로 둔다.
		out := map[string]float64{}
		for _, k := range ComponentNames {
			out[k] = 0
		}
		for key, value := range e.Weights {
			if value >= 0 {
				out[key] = value
			}
		}
		return out
	}
	return defaults
}

// equalWeights는 7종 component에 균등 배분한 fallback weight다.
func equalWeights() map[string]float64 {
	out := map[string]float64{}
	for _, k := range ComponentNames {
		out[k] = 1.0 / float64(len(ComponentNames))
	}
	return out
}

// weightProfileDoc은 configs/match-weights-v1.yaml의 최상위 구조다.
type weightProfileDoc struct {
	Version   string                        `json:"version"`
	Profiles  map[string]map[string]float64 `json:"profiles"`
	Selection Selection                     `json:"selection"`
	Scoring   ScoringParams                 `json:"scoring"`
}

// LoadWeightProfileErr는 path의 YAML weight-profile 파일에서 profile의 weight map을 읽는다.
// 파일 읽기/parse 실패 또는 profile 부재는 에러로 반환한다(호출자가 대체 여부를 명시적으로 결정).
func LoadWeightProfileErr(path, profile string) (map[string]float64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read match weights %s: %w", path, err)
	}
	var doc weightProfileDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse match weights %s: %w", path, err)
	}
	weights, ok := doc.Profiles[profile]
	if !ok || len(weights) == 0 {
		return nil, fmt.Errorf("match weights %s: profile %q not found", path, profile)
	}
	return weights, nil
}

// LoadWeightProfile은 LoadWeightProfileErr와 같되, 실패 시 경고 로그를 남기고 균등 가중치를 반환한다.
func LoadWeightProfile(path, profile string) map[string]float64 {
	weights, err := LoadWeightProfileErr(path, profile)
	if err != nil {
		log.Printf("[P3] WARNING: %v — falling back to equal weights", err)
		return equalWeights()
	}
	return weights
}

// Selection은 P7 판정 → 프로필 자동 선택 규칙이다.
type Selection struct {
	Order    []string          `json:"order"`
	Profiles map[string]string `json:"profiles"`
}

// LoadSelection은 가중치 파일의 selection 블록을 읽는다.
func LoadSelection(path string) (Selection, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Selection{}, fmt.Errorf("read match weights %s: %w", path, err)
	}
	var doc weightProfileDoc
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return Selection{}, fmt.Errorf("parse match weights %s: %w", path, err)
	}
	if len(doc.Selection.Order) == 0 || len(doc.Selection.Profiles) == 0 {
		return Selection{}, fmt.Errorf("match weights %s: selection.order/profiles required", path)
	}
	return doc.Selection, nil
}

// Select는 성립한 원인 중 order 순서상 첫 원인의 프로필을 고른다. 성립 원인이 없으면 fallback.
func (s Selection) Select(rep *types.InefficiencyReport, fallback string) (string, string) {
	if rep == nil {
		return fallback, "P7 진단 결과 없음 → 기본 프로필"
	}
	byCause := map[string]types.CauseJudgment{}
	for _, c := range rep.Causes {
		byCause[c.Cause] = c
	}
	var established []string
	for _, cause := range s.Order {
		if c, ok := byCause[cause]; ok && c.Verdict == types.VerdictEstablished {
			established = append(established, cause)
		}
	}
	if len(established) == 0 {
		return fallback, "성립한 비효율 원인 없음 → 기본 프로필"
	}
	first := established[0]
	if p := s.Profiles[first]; p != "" {
		return p, fmt.Sprintf("성립 원인 %v 중 우선순위 %s: %s", established, first, byCause[first].Reason)
	}
	return fallback, "원인 " + first + "에 대응 프로필 없음 → 기본 프로필"
}

func available(score, weight float64, spec, evidence string, inputs map[string]float64) types.MatchComponent {
	return types.MatchComponent{Score: &score, Availability: "available", Weight: weight, Evidence: []string{evidence}, SpecScore: spec, Inputs: inputs}
}

// unavailable은 입력이 없는 component다(score=nil, 점수 산정 제외).
func unavailable(weight float64, spec, why string) types.MatchComponent {
	return types.MatchComponent{Availability: "unavailable", Weight: weight, Evidence: []string{why}, SpecScore: spec}
}

// tierFit: 요구 티어 이상 제공 100, 한 단계 부족마다 감점(2티어: 0점), 요구·후보 티어 불명이면 unavailable.
func tierFit(node NodeCapability, in Input, weight float64) types.MatchComponent {
	if strings.TrimSpace(in.RequiredTier) == "" {
		return unavailable(weight, SpecStorageTier, "required tier unknown (ActionPlan required_tier 없음)")
	}
	req := tierRank(in.RequiredTier, in.TierMapping)
	if req < 0 {
		return unavailable(weight, SpecStorageTier, "required tier unrankable: "+in.RequiredTier)
	}
	best := bestRank(node, in.TierMapping)
	if best < 0 {
		return unavailable(weight, SpecStorageTier, "candidate node tier unknown")
	}
	inputs := map[string]float64{"required_rank": float64(req), "node_best_rank": float64(best)}
	if best <= req {
		return available(100, weight, SpecStorageTier, fmt.Sprintf("node tiers %v meet required %s", node.Tiers, in.RequiredTier), inputs)
	}
	step := in.params.TierStepPerLevel
	if in.TierMapping != nil {
		step = 100 // 2티어: 한 단계 부족 = 요구 미충족
	}
	score := 100.0 - step*float64(best-req)
	if score < 0 {
		score = 0
	}
	return available(score, weight, SpecStorageTier, fmt.Sprintf("node tiers %v below required %s", node.Tiers, in.RequiredTier), inputs)
}

// headroom = min(cpu_free_ratio, mem_free_ratio)×100 — 여유 비율에 비례한 연속 점수(포화 구간 없음).
// 자원 미상이면 unavailable.
func headroom(nr NodeResource, weight float64) types.MatchComponent {
	if nr.AllocatableCPU <= 0 || nr.AllocatableMemMi <= 0 {
		return unavailable(weight, SpecResourceFit, "node resources unavailable")
	}
	cpuFree := (nr.AllocatableCPU - nr.RequestedCPU) / nr.AllocatableCPU
	memFree := (nr.AllocatableMemMi - nr.RequestedMemMi) / nr.AllocatableMemMi
	free := cpuFree
	if memFree < free {
		free = memFree
	}
	if free < 0 {
		free = 0
	}
	if free > 1 {
		free = 1
	}
	return available(free*100, weight, SpecResourceFit, "headroom = min(cpu,mem) free ratio × 100 from allocatable-requested",
		map[string]float64{"cpu_free_ratio": cpuFree, "mem_free_ratio": memFree})
}

// candidateCongestion은 후보 노드의 혼잡 관측값을 찾는다.
func candidateCongestion(node string, in Input) (NodeCongestion, bool) {
	if c, ok := in.NodeCongestion[node]; ok {
		return c, c.QueueDepth != nil || c.WaitRatio != nil
	}
	s := in.Snapshot
	if s == nil || s.Node == "" || s.Node != node {
		return NodeCongestion{}, false
	}
	c := NodeCongestion{Source: "snapshot " + s.SnapshotID}
	if s.NodeMetrics != nil {
		if q, ok := s.NodeMetrics.Metrics["queue_depth"]; ok && q.Availability == "available" && q.Value != nil {
			c.QueueDepth = ptr(*q.Value)
		}
	}
	if c.QueueDepth == nil {
		if v, ok := sampleVal(s.Metrics.QueueDepth); ok {
			c.QueueDepth = ptr(v)
		}
	}
	if v, ok := sampleVal(s.Metrics.StorageWaitRatio); ok {
		c.WaitRatio = ptr(v)
	}
	return c, c.QueueDepth != nil || c.WaitRatio != nil
}

// congestion: 혼잡도 raw = max(queue_depth/scoring.queue_depth_saturation, wait_ratio)×100(0~100), score = 100 - raw(적합도).
// 후보 노드의 관측값이 없으면 unavailable(다른 노드 값을 빌려 쓰지 않는다).
func congestion(node string, in Input, weight float64) types.MatchComponent {
	c, ok := candidateCongestion(node, in)
	if !ok {
		return unavailable(weight, SpecCongestionPenalty, "no congestion observation for candidate node "+node)
	}
	raw := 0.0
	inputs := map[string]float64{}
	if c.QueueDepth != nil {
		inputs["queue_depth"] = *c.QueueDepth
		if v := *c.QueueDepth / in.params.QueueDepthSaturation * 100; v > raw { // 포화 깊이 = 100%
			raw = v
		}
	}
	if c.WaitRatio != nil {
		inputs["storage_wait_ratio"] = *c.WaitRatio
		if v := *c.WaitRatio * 100; v > raw {
			raw = v
		}
	}
	if raw > 100 {
		raw = 100
	}
	comp := available(100-raw, weight, SpecCongestionPenalty, fmt.Sprintf("congestion raw=%.2f (max(queue/%g, wait)×100, %s) → score=100-raw (%s)", raw, in.params.QueueDepthSaturation, in.params.Source, c.Source), inputs)
	comp.Raw = ptr(raw)
	return comp
}

// moveCost: 이동 비용 raw = (bytes/network)/scoring.move_cost_budget_seconds×100, score = 100 - raw. network 미상이면 unavailable.
func moveCost(moveBytes, netBps, weight float64, p ScoringParams) types.MatchComponent {
	if netBps <= 0 {
		return unavailable(weight, SpecMoveCost, "network throughput unavailable: 노드 간 가용 대역 측정 수단 없음(이동 바이트도 공유 PV 유지 마이그레이션에서는 정의되지 않음)")
	}
	seconds := moveBytes / netBps
	raw := seconds / p.MoveCostBudgetSeconds * 100
	if raw > 100 {
		raw = 100
	}
	if raw < 0 {
		raw = 0
	}
	comp := available(100-raw, weight, SpecMoveCost, fmt.Sprintf("move cost raw from bytes/network over %gs budget (%s) → score=100-raw", p.MoveCostBudgetSeconds, p.Source),
		map[string]float64{"move_bytes": moveBytes, "network_bps": netBps})
	comp.Raw = ptr(raw)
	return comp
}

// dataLocality: 볼륨 저장 노드와 같으면 100, 같은 랙 scoring.same_rack_score, 원격 0. 저장 위치 불명이면 unavailable.
func dataLocality(node string, in Input, weight float64) types.MatchComponent {
	if in.StorageNodeID == "" {
		why := "volume storage node unknown"
		if in.StorageReason != "" {
			why += ": " + in.StorageReason
		}
		return unavailable(weight, SpecDataLocality, why)
	}
	if node == in.StorageNodeID {
		return available(100, weight, SpecDataLocality, "same node as volume storage node "+in.StorageNodeID, nil)
	}
	if r := in.NodeRacks[node]; r != "" && in.StorageRackID != "" && r == in.StorageRackID {
		return available(in.params.SameRackScore, weight, SpecDataLocality, fmt.Sprintf("same rack %s as volume storage node %s (same_rack_score %g, %s)", r, in.StorageNodeID, in.params.SameRackScore, in.params.Source), nil)
	}
	return available(0, weight, SpecDataLocality, "remote from volume storage node "+in.StorageNodeID, nil)
}

// ioPattern: 랜덤·소형·동기화 I/O는 Tier1 제공 후보 100, Tier2만이면 0. 순차 대용량은 둘 다 100.
func ioPattern(node NodeCapability, in Input, weight float64) types.MatchComponent {
	if in.IOType == "" {
		return unavailable(weight, SpecIOPattern, "I/O type unknown (P7 io_type 미분류)")
	}
	best := bestRank(node, in.TierMapping)
	if best < 0 {
		return unavailable(weight, SpecIOPattern, "candidate node tier unknown")
	}
	if in.IOType == "sequential_large" {
		return available(100, weight, SpecIOPattern, "sequential large I/O served by any tier", map[string]float64{"node_best_rank": float64(best)})
	}
	if best == 0 {
		return available(100, weight, SpecIOPattern, in.IOType+" I/O on top-tier candidate", map[string]float64{"node_best_rank": 0})
	}
	return available(0, weight, SpecIOPattern, in.IOType+" I/O needs top tier but candidate offers lower tiers only", map[string]float64{"node_best_rank": float64(best)})
}

// pipelineStage: 이전 단계와 같은 노드 100, 같은 랙 scoring.same_rack_score, 그 외 0. 이전 단계 위치 불명이면 unavailable.
func pipelineStage(node string, in Input, weight float64) types.MatchComponent {
	if in.PrevStageNode == "" {
		why := "previous stage location unknown"
		if in.PrevStageReason != "" {
			why += ": " + in.PrevStageReason
		}
		return unavailable(weight, SpecPipelineStage, why)
	}
	if node == in.PrevStageNode {
		return available(100, weight, SpecPipelineStage, "same node as previous stage "+in.PrevStageNode, nil)
	}
	if r := in.NodeRacks[node]; r != "" && r == in.NodeRacks[in.PrevStageNode] {
		return available(in.params.SameRackScore, weight, SpecPipelineStage, fmt.Sprintf("same rack as previous stage %s (same_rack_score %g, %s)", in.PrevStageNode, in.params.SameRackScore, in.params.Source), nil)
	}
	return available(0, weight, SpecPipelineStage, "different node/rack from previous stage "+in.PrevStageNode, nil)
}

func sampleVal(s types.MetricSample) (float64, bool) {
	if s.Availability != "available" || s.Stale || s.Value == nil {
		return 0, false
	}
	return *s.Value, true
}

// componentList는 MatchComponents를 이름과 함께 순회한다.
func componentList(c types.MatchComponents) []struct {
	Name string
	Comp *types.MatchComponent
} {
	out := []struct {
		Name string
		Comp *types.MatchComponent
	}{{"tier_fit", &c.TierFit}, {"headroom", &c.Headroom}, {"congestion", &c.Congestion}, {"move_cost", &c.MoveCost},
		{"data_locality", c.DataLocality}, {"io_pattern", c.IOPattern}, {"pipeline_stage", c.PipelineStage}}
	return out
}

// ComponentList는 로그·하네스용으로 component를 이름 순서대로 반환한다.
func ComponentList(c types.MatchComponents) []struct {
	Name string
	Comp *types.MatchComponent
} {
	return componentList(c)
}

// finalScore는 available component(Score!=nil, weight>0)의 가중 평균이다. 하나도 없으면 nil.
// 제외된(unavailable) component 이름을 함께 반환한다.
func finalScore(c types.MatchComponents) (*float64, []string) {
	sum, denom := 0.0, 0.0
	var excluded []string
	for _, item := range componentList(c) {
		if item.Comp == nil {
			continue
		}
		if item.Comp.Score == nil {
			if item.Comp.Weight > 0 {
				excluded = append(excluded, item.Name)
			}
			continue
		}
		sum += *item.Comp.Score * item.Comp.Weight
		denom += item.Comp.Weight
	}
	if denom == 0 {
		return nil, excluded
	}
	v := sum / denom
	return &v, excluded
}

func matchID(snapshotID, contextID string) string {
	digest := sha256.Sum256([]byte(snapshotID + "\x00" + contextID))
	return "match-" + hex.EncodeToString(digest[:12])
}
