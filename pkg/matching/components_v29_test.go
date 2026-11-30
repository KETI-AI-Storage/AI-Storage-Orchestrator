package matching

import (
	"os"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"ai-storage-orchestrator/pkg/tier"
	"ai-storage-orchestrator/pkg/types"
)

func f64p(v float64) *float64 { return &v }

func loadMapping(t *testing.T) *tier.Mapping {
	t.Helper()
	m, err := tier.LoadMapping(filepath.Join("..", "..", "configs", "tier-mapping-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

var allWeights = map[string]float64{"tier_fit": 1, "headroom": 1, "congestion": 1, "move_cost": 1, "data_locality": 1, "io_pattern": 1, "pipeline_stage": 1}

func TestNewComponentsUnavailableWithoutInputsAndExcluded(t *testing.T) {
	in := Input{
		Context:       &types.ContextEnvelopeV1{TraceID: "t", ContextID: "c"},
		Nodes:         []NodeCapability{{Node: "n1"}},
		NodeResources: []NodeResource{{Node: "n1", AllocatableCPU: 10, RequestedCPU: 5, AllocatableMemMi: 1000, RequestedMemMi: 500}},
	}
	res := Engine{Weights: allWeights}.Score(in)
	c := res.Candidates[0]
	for name, comp := range map[string]types.MatchComponent{"data_locality": *c.Components.DataLocality, "io_pattern": *c.Components.IOPattern, "pipeline_stage": *c.Components.PipelineStage, "tier_fit": c.Components.TierFit, "move_cost": c.Components.MoveCost} {
		if comp.Availability != "unavailable" || comp.Score != nil || len(comp.Evidence) == 0 {
			t.Fatalf("%s must be unavailable with reason: %+v", name, comp)
		}
	}
	// headroom만 측정 → 최종 점수 = headroom 점수(나머지 제외)
	if c.FinalScore == nil || math.Abs(*c.FinalScore-*c.Components.Headroom.Score) > 1e-9 {
		t.Fatalf("final must equal the only measured component: final=%v headroom=%v", c.FinalScore, c.Components.Headroom.Score)
	}
}

func TestSpecScoreMappingOnEveryComponent(t *testing.T) {
	res := Engine{Weights: allWeights}.Score(Input{Nodes: []NodeCapability{{Node: "n1"}}})
	c := res.Candidates[0].Components
	want := map[string]string{
		"tier_fit": SpecStorageTier, "io_pattern": SpecIOPattern, "data_locality": SpecDataLocality, "pipeline_stage": SpecPipelineStage,
		"congestion": SpecCongestionPenalty, "headroom": SpecResourceFit, "move_cost": SpecMoveCost,
	}
	got := map[string]string{"tier_fit": c.TierFit.SpecScore, "io_pattern": c.IOPattern.SpecScore, "data_locality": c.DataLocality.SpecScore,
		"pipeline_stage": c.PipelineStage.SpecScore, "congestion": c.Congestion.SpecScore, "headroom": c.Headroom.SpecScore, "move_cost": c.MoveCost.SpecScore}
	for k, v := range want {
		if got[k] != v || v == "" {
			t.Fatalf("%s spec_score = %q want %q", k, got[k], v)
		}
	}
}

func TestDataLocalityAndPipelineStage(t *testing.T) {
	in := Input{
		Nodes:         []NodeCapability{{Node: "same"}, {Node: "rackmate"}, {Node: "far"}},
		StorageNodeID: "same", NodeRacks: map[string]string{"same": "r1", "rackmate": "r1", "far": "r2"}, StorageRackID: "r1",
		PrevStageNode: "rackmate",
	}
	res := Engine{Weights: map[string]float64{"data_locality": 1, "pipeline_stage": 1}}.Score(in)
	byNode := map[string]types.MatchCandidate{}
	for _, c := range res.Candidates {
		byNode[c.Node] = c
	}
	if *byNode["same"].Components.DataLocality.Score != 100 || *byNode["rackmate"].Components.DataLocality.Score != 60 || *byNode["far"].Components.DataLocality.Score != 0 {
		t.Fatalf("locality scores wrong: %+v", byNode)
	}
	if *byNode["rackmate"].Components.PipelineStage.Score != 100 || *byNode["same"].Components.PipelineStage.Score != 60 || *byNode["far"].Components.PipelineStage.Score != 0 {
		t.Fatalf("pipeline scores wrong")
	}
	if !strings.Contains(strings.Join(byNode["far"].Components.DataLocality.Evidence, " "), "same") {
		t.Fatalf("evidence must name storage node: %v", byNode["far"].Components.DataLocality.Evidence)
	}
}

func TestIOPatternAndTwoTierFitWithMapping(t *testing.T) {
	m := loadMapping(t)
	in := Input{
		TierMapping:  m,
		RequiredTier: "NVME", // → Tier1
		IOType:       "random_small",
		Nodes:        []NodeCapability{{Node: "nvme", Tiers: []string{"NVME"}}, {Node: "hdd", Tiers: []string{"HDD"}}, {Node: "cache", Tiers: []string{"L1"}}},
	}
	res := Engine{Weights: map[string]float64{"tier_fit": 1, "io_pattern": 1}}.Score(in)
	byNode := map[string]types.MatchCandidate{}
	for _, c := range res.Candidates {
		byNode[c.Node] = c
	}
	if *byNode["nvme"].Components.TierFit.Score != 100 || *byNode["hdd"].Components.TierFit.Score >= 100 || !byNode["nvme"].Eligible || byNode["hdd"].Eligible {
		t.Fatalf("2-tier fit wrong: %+v", byNode)
	}
	// 레거시 L1 노드는 2티어 정규화로 NVME(Tier1)이 되어 Tier1 요구를 만족한다
	if !byNode["cache"].Eligible || *byNode["cache"].Components.TierFit.Score != 100 {
		t.Fatalf("legacy L1 node should normalize to Tier1: %+v", byNode["cache"])
	}
	if *byNode["nvme"].Components.IOPattern.Score != 100 || *byNode["hdd"].Components.IOPattern.Score != 0 {
		t.Fatalf("io pattern wrong")
	}
	in.IOType = "sequential_large"
	res = Engine{Weights: map[string]float64{"io_pattern": 1}}.Score(in)
	for _, c := range res.Candidates {
		if *c.Components.IOPattern.Score != 100 {
			t.Fatalf("sequential large is served by both tiers: %+v", c)
		}
	}
}

func TestCongestionUsesCandidateNodeAndKeepsRawSeparate(t *testing.T) {
	in := Input{
		Nodes:          []NodeCapability{{Node: "busy"}, {Node: "unknown"}},
		NodeCongestion: map[string]NodeCongestion{"busy": {QueueDepth: f64p(32), WaitRatio: f64p(0.1), Source: "snapshot s1"}},
	}
	res := Engine{Weights: map[string]float64{"congestion": 1}}.Score(in)
	var busy, unk types.MatchCandidate
	for _, c := range res.Candidates {
		if c.Node == "busy" {
			busy = c
		} else {
			unk = c
		}
	}
	cg := busy.Components.Congestion
	// raw = 혼잡도 50(queue 32/64), score = 반전된 적합도 50 — 둘을 분리해 기록한다
	if cg.Raw == nil || *cg.Raw != 50 || cg.Score == nil || *cg.Score != 50 {
		t.Fatalf("congestion raw/score = %+v", cg)
	}
	if unk.Components.Congestion.Availability != "unavailable" {
		t.Fatalf("candidate without observation must be unavailable: %+v", unk.Components.Congestion)
	}
}

func TestSelectProfileFromDiagnosis(t *testing.T) {
	sel, err := LoadSelection(filepath.Join("..", "..", "configs", "match-weights-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	rep := &types.InefficiencyReport{Causes: []types.CauseJudgment{
		{Cause: types.CauseTierMismatch, Verdict: types.VerdictEstablished, Reason: "r1"},
		{Cause: types.CauseQueueContention, Verdict: types.VerdictEstablished, Reason: "r2"},
		{Cause: types.CauseLocalityLoss, Verdict: types.VerdictUndetermined},
	}}
	p, why := sel.Select(rep, "migration-policy")
	if p != "io-congestion" || !strings.Contains(why, "queue_contention") {
		t.Fatalf("priority: got %s (%s)", p, why)
	}
	p, why = sel.Select(&types.InefficiencyReport{}, "migration-policy")
	if p != "migration-policy" || why == "" {
		t.Fatalf("fallback: %s %s", p, why)
	}
	p, _ = sel.Select(nil, "default")
	if p != "default" {
		t.Fatalf("nil report fallback = %s", p)
	}
	for _, prof := range []string{"default", "tier-mismatch", "io-congestion", "migration-policy", "locality-loss", "stage-retransfer"} {
		w, err := LoadWeightProfileErr(filepath.Join("..", "..", "configs", "match-weights-v1.yaml"), prof)
		if err != nil || len(w) != 7 {
			t.Fatalf("profile %s must define 7 components: %v %v", prof, w, err)
		}
	}
}

// headroom은 여유 비율에 비례한 연속 점수다(20% 초과 포화 제거). 4.80 실측 형태: master vs 유휴 devmaster.
func TestHeadroomIsContinuousAboveTwentyPercent(t *testing.T) {
	in := Input{
		Nodes: []NodeCapability{{Node: "master"}, {Node: "idle"}},
		NodeResources: []NodeResource{
			{Node: "master", AllocatableCPU: 32, RequestedCPU: 9.2, AllocatableMemMi: 31.9 * 1024, RequestedMemMi: 16.3 * 1024},
			{Node: "idle", AllocatableCPU: 8, RequestedCPU: 0.1, AllocatableMemMi: 32 * 1024, RequestedMemMi: 128},
		},
	}
	res := Engine{Weights: map[string]float64{"headroom": 1}}.Score(in)
	by := map[string]float64{}
	for _, c := range res.Candidates {
		by[c.Node] = *c.Components.Headroom.Score
	}
	if !(by["idle"] > by["master"]) || by["master"] >= 100 || by["idle"] <= 90 {
		t.Fatalf("headroom must separate nodes above 20%% free: %v", by)
	}
	// master: min(cpu free 0.7125, mem free 0.489) = 0.489 → 48.9
	if math.Abs(by["master"]-100*(1-16.3/31.9)) > 1e-6 {
		t.Fatalf("master headroom = %v", by["master"])
	}
}

// 점수 산식 파라미터(대기열 포화 깊이·이동 비용 예산·같은 랙 점수·티어 한 단계 감점)는 코드가 아니라 설정 파일 값이다(리뷰 B2).
func TestScoringParamsFromConfig(t *testing.T) {
	p, err := LoadScoringParams(filepath.Join("..", "..", "configs", "match-weights-v1.yaml"))
	if err != nil || p.QueueDepthSaturation <= 0 || p.MoveCostBudgetSeconds <= 0 || p.SameRackScore <= 0 || p.TierStepPerLevel <= 0 {
		t.Fatalf("params = %+v err=%v", p, err)
	}
	bad := filepath.Join(t.TempDir(), "w.yaml")
	_ = os.WriteFile(bad, []byte("version: x\nprofiles: {default: {tier_fit: 1}}\n"), 0o644)
	if _, err := LoadScoringParams(bad); err == nil {
		t.Fatal("missing scoring section must be an error (no silent constants)")
	}
}

func TestEngineUsesScoringParams(t *testing.T) {
	in := Input{Nodes: []NodeCapability{{Node: "busy"}},
		NodeCongestion: map[string]NodeCongestion{"busy": {QueueDepth: f64p(32), Source: "s"}}}
	p := ScoringParams{QueueDepthSaturation: 128, MoveCostBudgetSeconds: 30, SameRackScore: 60, TierStepPerLevel: 25, Source: "test"}
	res := Engine{Weights: map[string]float64{"congestion": 1}, Params: p}.Score(in)
	cg := res.Candidates[0].Components.Congestion
	if cg.Raw == nil || *cg.Raw != 25 || !strings.Contains(strings.Join(cg.Evidence, " "), "128") {
		t.Fatalf("queue saturation param not applied: %+v", cg)
	}
}
