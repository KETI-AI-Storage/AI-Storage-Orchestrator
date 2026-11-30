package operatorfacade

import (
	"context"
	"fmt"
	"strings"

	"ai-storage-orchestrator/pkg/matching"
	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/tier"
	"ai-storage-orchestrator/pkg/types"
)

// P7Match는 P7 진단 결과로 만든 P3 Match 입력 보강이다.
type P7Match struct {
	Report        *types.InefficiencyReport
	Profile       string
	ProfileReason string
	RequiredTier  string
	TierMapping   *tier.Mapping
	IOType        string
	StorageNode   string
	StorageRack   string
	StorageReason string
	PrevStageNode string
	PrevReason    string
	Congestion    map[string]matching.NodeCongestion
}

// P7MatchContext는 before 스냅샷과 같은 trace 이력으로 4대 원인을 판정하고, 그 결과로 프로필을 고른 뒤
// Match 입력(required_tier, 2티어 매핑, io_type, 저장 위치, 이전 단계 위치, 후보 노드 혼잡)을 준비한다.
func P7MatchContext(plan *types.ActionPlanV1, before *types.StorageSnapshotV1, hist []*types.StorageSnapshotV1,
	rules *metrics.InefficiencyRules, sel matching.Selection, mapping *tier.Mapping, fallback string) P7Match {
	p := P7Match{RequiredTier: stringParameter(plan.Parameters, "required_tier"), TierMapping: mapping, Congestion: map[string]matching.NodeCongestion{}}
	if rules != nil && before != nil {
		p.Report = metrics.DiagnoseInefficiency(metrics.InefficiencyInput{Snapshot: before, History: hist}, *rules)
	}
	if len(sel.Order) > 0 {
		p.Profile, p.ProfileReason = sel.Select(p.Report, fallback)
	} else {
		p.Profile, p.ProfileReason = fallback, "프로필 선택 규칙(selection) 없음 → 기본 프로필"
	}
	p.IOType = metrics.IOTypeOf(p.Report)
	if before != nil && before.Connection != nil {
		if sn := before.Connection.StorageNodeID; sn != nil && sn.Availability == "available" {
			p.StorageNode = sn.Value
		} else if sn != nil {
			p.StorageReason = sn.Reason
		}
		if rk := before.Connection.RackID; rk != nil && rk.Availability == "available" {
			p.StorageRack = rk.Value
		}
	}
	if before != nil {
		if node, stage, ok := metrics.PrevStageLocation(before, hist); ok {
			p.PrevStageNode = node
			p.PrevReason = "previous stage " + stage
		} else {
			p.PrevReason = "이번 단계 입력 PVC를 쓴 이전 단계 관측 기록 없음"
		}
	}
	// 후보 노드 혼잡: 그 노드에서 수집된 가장 최근 스냅샷(이력)의 노드 대기열·파드 대기 비율.
	latest := map[string]*types.StorageSnapshotV1{}
	for _, h := range append(append([]*types.StorageSnapshotV1(nil), hist...), before) {
		if h == nil || h.Node == "" {
			continue
		}
		if cur, ok := latest[h.Node]; !ok || h.CollectedAt.After(cur.CollectedAt) {
			latest[h.Node] = h
		}
	}
	for node, s := range latest {
		c := matching.NodeCongestion{Source: "snapshot " + s.SnapshotID}
		if s.NodeMetrics != nil {
			if q, ok := s.NodeMetrics.Metrics["queue_depth"]; ok && q.Availability == "available" && q.Value != nil {
				v := *q.Value
				c.QueueDepth = &v
			}
		}
		if w := s.Metrics.StorageWaitRatio; w.Availability == "available" && w.Value != nil && !w.Stale {
			v := *w.Value
			c.WaitRatio = &v
		}
		if c.QueueDepth != nil || c.WaitRatio != nil {
			p.Congestion[node] = c
		}
	}
	return p
}

// Apply는 Match 입력에 P7 보강을 싣는다.
func (p P7Match) Apply(in matching.Input) matching.Input {
	if in.RequiredTier == "" {
		in.RequiredTier = p.RequiredTier
	}
	in.TierMapping = p.TierMapping
	in.IOType = p.IOType
	in.StorageNodeID, in.StorageRackID, in.StorageReason = p.StorageNode, p.StorageRack, p.StorageReason
	in.PrevStageNode, in.PrevStageReason = p.PrevStageNode, p.PrevReason
	in.NodeCongestion = p.Congestion
	in.Profile, in.ProfileReason = p.Profile, p.ProfileReason
	return in
}

// LogLines는 P3 로그(선택 프로필·사유·후보별 요소 입력값과 점수)를 만든다.
func MatchLogLines(res *types.MatchResultV1) []string {
	var out []string
	if res == nil {
		return out
	}
	out = append(out, fmt.Sprintf("match profile=%s reason=%s", res.Profile, res.ProfileReason))
	for _, c := range res.Candidates {
		final := "unavailable"
		if c.FinalScore != nil {
			final = fmt.Sprintf("%.2f", *c.FinalScore)
		}
		out = append(out, fmt.Sprintf("match candidate node=%s eligible=%v final=%s evidence=%s", c.Node, c.Eligible, final, strings.Join(c.Evidence, "; ")))
		for _, item := range matching.ComponentList(c.Components) {
			comp := item.Comp
			if comp == nil {
				continue
			}
			score, raw := "-", "-"
			if comp.Score != nil {
				score = fmt.Sprintf("%.2f", *comp.Score)
			}
			if comp.Raw != nil {
				raw = fmt.Sprintf("%.2f", *comp.Raw)
			}
			var inputs []string
			for k, v := range comp.Inputs {
				inputs = append(inputs, fmt.Sprintf("%s=%.4g", k, v))
			}
			out = append(out, fmt.Sprintf("match component node=%s name=%s spec=%q availability=%s weight=%.2f raw=%s score=%s inputs={%s} evidence=%s",
				c.Node, item.Name, comp.SpecScore, comp.Availability, comp.Weight, raw, score, strings.Join(sortedStrings(inputs), ","), strings.Join(comp.Evidence, "; ")))
		}
	}
	return out
}

func sortedStrings(s []string) []string {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
	return s
}

// PreviewDeps는 P3 미리보기 계산 의존성이다.
type PreviewDeps struct {
	Snapshots interface {
		GetLatestByTrace(ctx context.Context, traceID string) (*types.StorageSnapshotV1, error)
		ListByTrace(ctx context.Context, traceID string) ([]*types.StorageSnapshotV1, error)
	}
	Nodes   MatchNodeSource
	Rules   *metrics.InefficiencyRules
	Mapping *tier.Mapping
	// Moves 는 워크로드 이동 이력(연속 2회 롤백된 후보를 뺀다, v2.13). nil 이면 빼지 않는다.
	Moves workloadMoveStore
}

// PreviewMatch는 closed loop와 같은 방식(P7 판정→프로필→입력 보강)으로 후보 노드 점수를 계산한다. 실행·저장은 하지 않는다.
func (d PreviewDeps) PreviewMatch(ctx context.Context, traceID string, candidates []string, requiredTier string) (*types.MatchResultV1, []string, error) {
	if d.Snapshots == nil {
		return nil, nil, fmt.Errorf("snapshot repository unavailable")
	}
	before, err := d.Snapshots.GetLatestByTrace(ctx, traceID)
	if err != nil || before == nil {
		return nil, nil, fmt.Errorf("no snapshot for trace %s: %v", traceID, err)
	}
	hist, _ := d.Snapshots.ListByTrace(ctx, traceID)
	sel, _ := matching.LoadSelection(matching.WeightsPath())
	plan := &types.ActionPlanV1{TraceID: traceID, Parameters: map[string]interface{}{}}
	if requiredTier != "" {
		plan.Parameters["required_tier"] = requiredTier
	}
	p7 := P7MatchContext(plan, before, hist, liveRules(d.Rules), sel, liveMapping(d.Mapping), "default")
	candidates, excludedLines := filterRollbackExcluded(ctx, d.Moves, traceID, before.Pod, candidates)
	if len(candidates) == 0 {
		return nil, excludedLines, fmt.Errorf("every candidate is excluded after consecutive rollbacks of this workload")
	}
	in := matching.Input{Context: &types.ContextEnvelopeV1{TraceID: traceID, ContextID: before.ContextID}, Snapshot: before}
	for _, n := range candidates {
		in.Nodes = append(in.Nodes, matching.NodeCapability{Node: n})
	}
	lines := excludedLines
	if d.Nodes != nil {
		if caps, res, err := d.Nodes.MatchNodes(ctx, candidates); err == nil {
			in.Nodes, in.NodeResources = caps, res
		} else {
			lines = append(lines, "match node inputs unavailable: "+err.Error())
		}
	}
	in = p7.Apply(in)
	w, err := matching.LoadWeightProfileErr(matching.WeightsPath(), p7.Profile)
	if err != nil {
		return nil, lines, err
	}
	res := matching.Engine{Weights: w, Params: matching.ScoringParamsOrDefault(matching.WeightsPath())}.Score(in)
	return res, append(lines, MatchLogLines(res)...), nil
}

// filterRollbackExcluded 는 이 워크로드(trace)가 연속 2회 롤백된 후보를 뺀다(보고서: 다음 순위 후보로 전환).
// pod 는 "ns/name"(스냅샷의 파드)이다. 이력을 읽지 못하면 후보를 그대로 둔다(사유 줄).
func filterRollbackExcluded(ctx context.Context, store workloadMoveStore, traceID, pod string, candidates []string) ([]string, []string) {
	if store == nil {
		return candidates, nil
	}
	ns := pod
	if i := strings.Index(pod, "/"); i >= 0 {
		ns = pod[:i]
	}
	moves, err := store.ListWorkloadMoves(ctx, ns, traceID)
	if err != nil {
		return candidates, []string{"rollback history unavailable: " + err.Error()}
	}
	ex := excludedAfterRollbacks(moves)
	var kept, lines []string
	for _, c := range candidates {
		if why, ok := ex[c]; ok {
			lines = append(lines, fmt.Sprintf("candidate %s %s", c, why))
			continue
		}
		kept = append(kept, c)
	}
	return kept, lines
}

// liveRules·liveMapping 은 설정 API(INT-07)로 공개된 값이 있으면 그것을 쓴다(없으면 기동 시 값).
// 규칙·매핑은 한 프로세스에 하나뿐이라 공개된 값이 곧 그 프로세스의 현재 값이다.
func liveRules(startup *metrics.InefficiencyRules) *metrics.InefficiencyRules {
	if live := metrics.Live(); live != nil {
		return live
	}
	return startup
}

func liveMapping(startup *tier.Mapping) *tier.Mapping {
	if live := tier.Live(); live != nil {
		return live
	}
	return startup
}
