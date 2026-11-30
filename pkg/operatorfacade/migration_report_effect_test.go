package operatorfacade

import (
	"context"
	"strings"
	"testing"
	"time"
)

// seqUsage 는 노드별 CPU% 를 순서대로 돌려준다(마지막 값 유지). 관측 구간은 늘 이동 뒤로 둔다.
type seqUsage struct {
	nodes    map[string][]float64
	calls    map[string]int
	podCPU   []float64
	podCalls int
}

func (u *seqUsage) NodeUsage(_ context.Context, node string) (NodeUsage, error) {
	if u.calls == nil {
		u.calls = map[string]int{}
	}
	seq := u.nodes[node]
	if len(seq) == 0 {
		return NodeUsage{}, context.DeadlineExceeded
	}
	i := u.calls[node]
	u.calls[node]++
	if i >= len(seq) {
		i = len(seq) - 1
	}
	return NodeUsage{CPUPercent: seq[i], Timestamp: time.Now().Add(time.Hour), Window: time.Minute}, nil
}

func (u *seqUsage) PodUsage(_ context.Context, _, _ string) (PodUsage, error) {
	i := u.podCalls
	u.podCalls++
	if i >= len(u.podCPU) {
		i = len(u.podCPU) - 1
	}
	return PodUsage{CPUMilli: u.podCPU[i], Timestamp: time.Now().Add(time.Hour), Window: time.Minute}, nil
}

func reportLoop(t *testing.T, u *seqUsage, control []string) MigrationClosedLoop {
	s, _ := testClosedLoop(t, true, closedLoopMetricReader{}, &closedLoopRunner{observation: MigrationObservation{Succeeded: true}})
	s.Usage = u
	s.Report = &ReportRule{Remeasure: time.Millisecond, Samples: 4, Interval: time.Millisecond, ImprovementMin: 0.1, DegradeMin: 0.1, MinSamples: 3}
	s.ControlNodes = func(context.Context) ([]string, error) { return control, nil }
	s.AfterSnapshotWait = time.Second
	return s
}

func TestMigrationReportEffectSuccessWithControlGroup(t *testing.T) {
	u := &seqUsage{nodes: map[string][]float64{
		"node-source": {89, 60, 61, 59, 60}, // 직전 1회 + 이동 후 4회
		"node-c":      {50, 50, 51, 49, 50}, // 비교군: 변화 없음
		"node-target": {20, 40, 40, 40, 40}, // 목적지는 비교군이 아니다
	}, podCPU: []float64{1000, 1500}}
	s := reportLoop(t, u, []string{"node-source", "node-target", "node-c"})
	plan := cpuPlan()
	plan.Parameters["before_samples_pct"] = []interface{}{90.0, 91.0} // 정책 엔진 연속 판정 3회 중 실측값
	res, err := s.Execute(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	e := res.Effect
	if e.Classification != "IMPROVED" || e.Report == nil || e.Report.Outcome != "success" || e.Report.SamplesBefore != 3 ||
		e.Report.SamplesAfter != 4 || !strings.Contains(e.Report.Control, "node-c") || strings.Contains(e.Report.Control, "node-target") {
		t.Fatalf("effect %+v report %+v", e, e.Report)
	}
	if e.Report.ControlRate == nil || *e.Report.ControlRate != 0 {
		t.Fatalf("control rate %v", e.Report.ControlRate)
	}
}

func TestMigrationReportEffectProgressDropIsFailure(t *testing.T) {
	u := &seqUsage{nodes: map[string][]float64{"node-source": {90, 60, 60, 60, 60}}, podCPU: []float64{1000, 500}}
	s := reportLoop(t, u, nil)
	plan := cpuPlan()
	plan.Parameters["before_samples_pct"] = []interface{}{90.0, 90.0}
	res, _ := s.Execute(context.Background(), plan)
	if res.Effect.Classification != "DEGRADED" || !strings.Contains(res.Effect.Reason, "progress fell") || res.Effect.Report.Control != "none" {
		t.Fatalf("%+v %+v", res.Effect, res.Effect.Report)
	}
}

func TestMigrationReportEffectTakesOwnBeforeSamplesWithoutPlanSamples(t *testing.T) {
	u := &seqUsage{nodes: map[string][]float64{"node-source": {90, 92, 88, 60, 60, 60, 60}}, podCPU: []float64{1000, 1200}}
	s := reportLoop(t, u, nil)
	res, _ := s.Execute(context.Background(), cpuPlan())
	if res.Effect.Report == nil || res.Effect.Report.SamplesBefore != 3 || res.Effect.Classification != "IMPROVED" {
		t.Fatalf("%+v %+v", res.Effect, res.Effect.Report)
	}
	if got := u.calls["node-source"]; got != 7 {
		t.Fatalf("source node read %d times, want 3 before + 4 after", got)
	}
}

func TestMigrationReportRuleTakesPlanCriteria(t *testing.T) {
	s := MigrationClosedLoop{Report: DefaultReportRule()}
	plan := cpuPlan()
	plan.Parameters["effect_improvement_min"] = 0.15
	plan.Parameters["effect_remeasure_seconds"] = 120.0
	r := s.reportRuleFor(plan)
	if r.ImprovementMin != 0.15 || r.Remeasure != 120*time.Second || s.Report.Remeasure != 300*time.Second {
		t.Fatalf("%+v (default must stay %s)", r, s.Report.Remeasure)
	}
}
