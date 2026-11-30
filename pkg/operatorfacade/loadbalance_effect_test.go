package operatorfacade

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// fakeNodeUsage 는 노드별 CPU %와 측정 구간 끝(ts)을 돌려준다. 값이 없으면 오류(미측정).
type fakeNodeUsage struct {
	cpu map[string]float64
	ts  func() time.Time
}

func (f *fakeNodeUsage) NodeUsage(ctx context.Context, node string) (NodeUsage, error) {
	v, ok := f.cpu[node]
	if !ok {
		return NodeUsage{}, fmt.Errorf("nodemetrics %s not found", node)
	}
	return NodeUsage{CPUPercent: v, Timestamp: f.ts(), Window: 15 * time.Second}, nil
}
func (f *fakeNodeUsage) PodUsage(ctx context.Context, ns, pod string) (PodUsage, error) {
	return PodUsage{}, fmt.Errorf("unused")
}

func newLBEffect(clock *fakeClock, usage *fakeNodeUsage) LoadbalanceEffect {
	usage.ts = clock.now
	return LoadbalanceEffect{Usage: usage, Rules: EffectRules{ReliefMinPoints: 10}, RulesSource: "test",
		FullWindow: 60 * time.Second, MaxWait: 30 * time.Second, PollInterval: 10 * time.Second, Now: clock.now, Sleep: clock.sleep}
}

func TestLoadbalanceBeforeIsMeasuredCPUSpreadPoints(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	e := newLBEffect(clock, &fakeNodeUsage{cpu: map[string]float64{"w1": 82, "w2": 22, "w3": 40}})
	s := e.CaptureLoadbalanceBefore(context.Background(), []string{"w1", "w2", "w3"})
	if !s.OK() || *s.Value != 60 {
		t.Fatalf("before = %+v, want 60 points (82-22)", s)
	}
	if s.Unit != "cpu_util_spread_points" || s.Extra["max_node"] != "w1" || s.Extra["min_node"] != "w2" {
		t.Fatalf("extra = %+v", s.Extra)
	}
}

func TestLoadbalanceUnmeasuredNodeIsExcludedAndListedNeverZero(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	e := newLBEffect(clock, &fakeNodeUsage{cpu: map[string]float64{"w1": 70, "w2": 30}})
	s := e.CaptureLoadbalanceBefore(context.Background(), []string{"w1", "w2", "w3"})
	if !s.OK() || *s.Value != 40 {
		t.Fatalf("before = %+v, want 40 over measured nodes only (w3 unmeasured, not 0)", s)
	}
	ex, _ := s.Extra["excluded_nodes"].(string)
	if !strings.Contains(ex, "w3") {
		t.Fatalf("excluded_nodes = %q, want w3 listed", ex)
	}
}

func TestLoadbalanceSpreadNeedsTwoMeasuredNodes(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	e := newLBEffect(clock, &fakeNodeUsage{cpu: map[string]float64{"w1": 70}})
	s := e.CaptureLoadbalanceBefore(context.Background(), []string{"w1", "w2"})
	if s.OK() || !strings.Contains(s.UnavailableReason, "at least 2") || !strings.Contains(s.UnavailableReason, "w2") {
		t.Fatalf("before = %+v, want unavailable (one measured node) naming w2", s)
	}
}

func TestLoadbalanceJudgeImprovedAfterFullWindowOnSameNodes(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	usage := &fakeNodeUsage{cpu: map[string]float64{"w1": 82, "w2": 22}}
	e := newLBEffect(clock, usage)
	before := e.CaptureLoadbalanceBefore(context.Background(), []string{"w1", "w2"})
	acted := clock.t.Add(5 * time.Second)
	clock.t = acted
	usage.cpu = map[string]float64{"w1": 55, "w2": 45}
	eff := e.JudgeLoadbalance(context.Background(), before, acted)
	if eff.Effect != types.EffectImproved || eff.Operator != "loadbalance" || eff.Basis != LoadbalanceEffectBasis {
		t.Fatalf("effect = %+v", eff)
	}
	if !eff.After.OK() || *eff.After.Value != 10 {
		t.Fatalf("after = %+v, want 10", eff.After)
	}
	if eff.After.WindowStart.Before(acted) {
		t.Fatalf("after window %s starts before the last move %s", eff.After.WindowStart, acted)
	}
}

func TestLoadbalanceJudgeUnknownWhenAfterNodeSetLosesANode(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	usage := &fakeNodeUsage{cpu: map[string]float64{"w1": 82, "w2": 22}}
	e := newLBEffect(clock, usage)
	before := e.CaptureLoadbalanceBefore(context.Background(), []string{"w1", "w2"})
	acted := clock.t
	usage.cpu = map[string]float64{"w1": 50}
	eff := e.JudgeLoadbalance(context.Background(), before, acted)
	if eff.Effect != types.EffectUnknown || !strings.Contains(eff.Reason, "w2") {
		t.Fatalf("effect = %+v, want UNKNOWN naming w2", eff)
	}
}

func TestLoadbalanceJudgeUnknownWhenBeforeUnavailable(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	e := newLBEffect(clock, &fakeNodeUsage{cpu: map[string]float64{}})
	before := e.CaptureLoadbalanceBefore(context.Background(), []string{"w1", "w2"})
	eff := e.JudgeLoadbalance(context.Background(), before, clock.t)
	if eff.Effect != types.EffectUnknown || eff.Verification != types.VerificationUnverified {
		t.Fatalf("effect = %+v", eff)
	}
}
