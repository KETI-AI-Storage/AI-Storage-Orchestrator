package operatorfacade

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/matching"
	"ai-storage-orchestrator/pkg/metrics"
	"ai-storage-orchestrator/pkg/tier"
	"ai-storage-orchestrator/pkg/types"
)

func fv(v float64) *float64 { return &v }

func TestP7DrivenMatchInputs(t *testing.T) {
	rules, err := metrics.LoadInefficiencyRules(filepath.Join("..", "..", "configs", "inefficiency-rules-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	sel, err := matching.LoadSelection(filepath.Join("..", "..", "configs", "match-weights-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := tier.LoadMapping(filepath.Join("..", "..", "configs", "tier-mapping-v1.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	before := &types.StorageSnapshotV1{SnapshotID: "b", TraceID: "tr", Node: "src", CollectedAt: time.Unix(2000, 0),
		Connection:  &types.SnapshotConnection{StageID: "train", StorageNodeID: &types.TextSample{Availability: "unavailable", Quality: "missing", Source: "none", Reason: "로컬 디스크 단일 구성으로 노드·랙 구분 없음"}},
		Volumes:     []types.VolumeMetrics{{PVC: "pvc-a", Metrics: map[string]types.MetricSample{"app_read_bytes": {Value: fv(10), Availability: "available", Quality: "measured", Source: "x"}}}},
		NodeMetrics: &types.NodeMetrics{Node: "src", Metrics: map[string]types.MetricSample{"queue_depth": {Value: fv(5), Availability: "available", Quality: "measured", Source: "x"}, "util_ratio": {Value: fv(0.95), Availability: "available", Quality: "measured", Source: "x"}}}}
	before.Metrics.StorageWaitRatio = types.MetricSample{Value: fv(0.5), Availability: "available", Quality: "measured", Source: "psi"}
	prev := &types.StorageSnapshotV1{SnapshotID: "p", TraceID: "tr", Node: "dst", CollectedAt: time.Unix(1000, 0),
		Connection:  &types.SnapshotConnection{StageID: "prep"},
		Volumes:     []types.VolumeMetrics{{PVC: "pvc-a", Metrics: map[string]types.MetricSample{"app_write_bytes": {Value: fv(10), Availability: "available", Quality: "measured", Source: "x"}}}},
		NodeMetrics: &types.NodeMetrics{Node: "dst", Metrics: map[string]types.MetricSample{"queue_depth": {Value: fv(1), Availability: "available", Quality: "measured", Source: "x"}}}}
	plan := &types.ActionPlanV1{TraceID: "tr", Parameters: map[string]interface{}{"required_tier": "NVME"}}
	p := P7MatchContext(plan, before, []*types.StorageSnapshotV1{prev, before}, &rules, sel, m, "migration-policy")
	if p.Report == nil || p.Profile != "io-congestion" || !strings.Contains(p.ProfileReason, "queue_contention") {
		t.Fatalf("profile = %s (%s)", p.Profile, p.ProfileReason)
	}
	in := p.Apply(matching.Input{})
	if in.RequiredTier != "NVME" || in.TierMapping == nil || in.PrevStageNode != "dst" || in.StorageNodeID != "" || !strings.Contains(in.StorageReason, "노드·랙") {
		t.Fatalf("input = %+v", in)
	}
	if c, ok := in.NodeCongestion["dst"]; !ok || c.QueueDepth == nil || *c.QueueDepth != 1 {
		t.Fatalf("candidate congestion from history snapshot missing: %+v", in.NodeCongestion)
	}
	// 규칙 없음 → fallback 프로필, 보고서 없음
	q := P7MatchContext(plan, before, nil, nil, sel, m, "migration-policy")
	if q.Profile != "migration-policy" || q.Report != nil {
		t.Fatalf("no rules = %+v", q)
	}
}
