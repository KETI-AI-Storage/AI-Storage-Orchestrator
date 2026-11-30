package operatorfacade

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

func ptrIn(t *testing.T, name string, p *float64, want float64) {
	t.Helper()
	if p == nil || math.Abs(*p-want) > 1e-6 {
		t.Fatalf("%s = %v, want %v", name, p, want)
	}
}

// v2.13 보고서 효과 판정: 비교군 변화율로 보정한 기댓값 대비 개선율 g 와 ±2×표준오차.
//
//	성공(IMPROVED) = g >= 10 % 이고 g > 2SE, 실패(DEGRADED) = g <= -10 % 이고 g < -2SE(크기 조건은 운영 보완),
//	그 밖은 판정 보류(NO_EFFECT), 측정 불가는 UNKNOWN.
func TestReportEffectSuccessWithoutControl(t *testing.T) {
	r := JudgeReportEffect(ReportEffectInput{Before: []float64{80, 82, 78}, After: []float64{60, 61, 59, 60},
		Direction: LowerIsBetter, ImprovementMin: 0.10, DegradeMin: 0.10, MinSamples: 3})
	if r.Effect != "IMPROVED" || r.Outcome != "success" || r.Control != "none" {
		t.Fatalf("%+v", r)
	}
	ptrIn(t, "expected", r.Expected, 80)
	ptrIn(t, "g", r.G, 0.25)
	if r.SE == nil || *r.SE <= 0 || *r.G <= 2**r.SE {
		t.Fatalf("se %v", r.SE)
	}
}

func TestReportEffectControlCorrection(t *testing.T) {
	// 비교군도 20 % 내려갔다(부하 전체 감소) → 기댓값 80×0.8 = 64. after 60 이면 개선 6.25 % → 성공 아님(보류).
	r := JudgeReportEffect(ReportEffectInput{Before: []float64{80, 80, 80}, After: []float64{60, 60, 60},
		ControlBefore: []float64{50, 50, 50}, ControlAfter: []float64{40, 40, 40},
		Direction: LowerIsBetter, ImprovementMin: 0.10, DegradeMin: 0.10, MinSamples: 3})
	ptrIn(t, "control rate", r.ControlRate, -0.2)
	ptrIn(t, "expected", r.Expected, 64)
	ptrIn(t, "g", r.G, 0.0625)
	if r.Effect != "NO_EFFECT" || r.Outcome != "pending" || !strings.HasPrefix(r.Control, "measured") {
		t.Fatalf("%+v", r)
	}
}

func TestReportEffectFailureNeedsMagnitudeAndSignificance(t *testing.T) {
	// 5 % 악화는 유의해도 실패 아님(크기 조건 -10 %) → 보류
	r := JudgeReportEffect(ReportEffectInput{Before: []float64{100, 100, 100}, After: []float64{105, 105, 105},
		Direction: LowerIsBetter, ImprovementMin: 0.10, DegradeMin: 0.10, MinSamples: 3})
	if r.Effect != "NO_EFFECT" {
		t.Fatalf("small significant degradation must be pending: %+v", r)
	}
	r = JudgeReportEffect(ReportEffectInput{Before: []float64{100, 101, 99}, After: []float64{130, 131, 129},
		Direction: LowerIsBetter, ImprovementMin: 0.10, DegradeMin: 0.10, MinSamples: 3})
	if r.Effect != "DEGRADED" || r.Outcome != "failure" {
		t.Fatalf("30 %% worse, significant → failure: %+v", r)
	}
	// 큰 변화지만 잡음이 커서 유의하지 않음 → 보류
	r = JudgeReportEffect(ReportEffectInput{Before: []float64{100, 20, 180}, After: []float64{130, 10, 250},
		Direction: LowerIsBetter, ImprovementMin: 0.10, DegradeMin: 0.10, MinSamples: 3})
	if r.Effect != "NO_EFFECT" || !strings.Contains(r.Reason, "2×SE") {
		t.Fatalf("not significant → pending: %+v", r)
	}
}

func TestReportEffectHigherIsBetterAndSampleRules(t *testing.T) {
	r := JudgeReportEffect(ReportEffectInput{Before: []float64{10, 10, 11}, After: []float64{13, 13, 13},
		Direction: HigherIsBetter, ImprovementMin: 0.10, DegradeMin: 0.10, MinSamples: 3})
	if r.Effect != "IMPROVED" {
		t.Fatalf("throughput up 25 %%: %+v", r)
	}
	r = JudgeReportEffect(ReportEffectInput{Before: []float64{80}, After: []float64{40, 40, 40},
		Direction: LowerIsBetter, ImprovementMin: 0.10, DegradeMin: 0.10, MinSamples: 3})
	if r.Effect != "NO_EFFECT" || r.Outcome != "pending" || !strings.Contains(r.Reason, "insufficient samples") {
		t.Fatalf("1 before sample → pending (insufficient samples): %+v", r)
	}
	r = JudgeReportEffect(ReportEffectInput{After: []float64{40}, Direction: LowerIsBetter, ImprovementMin: 0.1, DegradeMin: 0.1, MinSamples: 3})
	if r.Effect != "UNKNOWN" || r.Outcome != "unmeasured" {
		t.Fatalf("no before at all → UNKNOWN (unmeasured): %+v", r)
	}
	r = JudgeReportEffect(ReportEffectInput{Before: []float64{0, 0, 0}, After: []float64{1, 1, 1}, Direction: LowerIsBetter,
		ImprovementMin: 0.1, DegradeMin: 0.1, MinSamples: 3})
	if r.Effect != "UNKNOWN" {
		t.Fatalf("expected value 0: ratio undefined → UNKNOWN: %+v", r)
	}
	// 비교군 표본이 모자라면 보정하지 않고 사유를 남긴다
	r = JudgeReportEffect(ReportEffectInput{Before: []float64{80, 80, 80}, After: []float64{60, 60, 60}, ControlBefore: []float64{50},
		Direction: LowerIsBetter, ImprovementMin: 0.10, DegradeMin: 0.10, MinSamples: 3})
	if !strings.HasPrefix(r.Control, "none") || r.ControlRate != nil {
		t.Fatalf("control without after samples is not used: %+v", r)
	}
}

// OperatorEffect 보고서 경로: 동작 직전 표본 3개, 동작 후 300초 뒤부터 15초 간격 4개를 재서 판정한다.
func TestOperatorEffectReportPathWaitsRemeasureAndSamples(t *testing.T) {
	now := time.Unix(10000, 0)
	var slept time.Duration
	vals := []float64{150, 148, 152} // before
	after := []float64{75, 74, 76, 75}
	calls := 0
	o := OperatorEffect{Operator: "scaling", Basis: "b", Direction: LowerIsBetter,
		Report: &ReportRule{Remeasure: 300 * time.Second, Samples: 4, Interval: 15 * time.Second, ImprovementMin: 0.1, DegradeMin: 0.1, MinSamples: 3},
		Now:    func() time.Time { return now },
		Sleep:  func(_ context.Context, d time.Duration) { slept += d; now = now.Add(d) },
		Measure: func(_ context.Context, notBefore time.Time) types.OperatorEffectSample {
			calls++
			var v float64
			if notBefore.IsZero() {
				v = vals[(calls-1)%len(vals)]
			} else {
				v = after[(calls-1-len(vals))%len(after)]
			}
			ws := now.Add(-time.Second)
			return types.OperatorEffectSample{Value: &v, WindowStart: &ws}
		}}
	before := o.CaptureBefore(context.Background())
	if s, _ := before.Extra["report_before_series"].([]float64); len(s) != 3 {
		t.Fatalf("before series %v", before.Extra)
	}
	acted := now
	eff := o.JudgeAfter(context.Background(), before, acted)
	if eff.Effect != types.EffectImproved || eff.Report == nil || eff.Report.Outcome != "success" || eff.Report.SamplesAfter != 4 ||
		eff.Report.RemeasureAfterSeconds != 300 || eff.Report.Control != "none" {
		t.Fatalf("%+v report=%+v", eff, eff.Report)
	}
	if now.Sub(acted) < 300*time.Second+45*time.Second {
		t.Fatalf("judged %s after the action, want >= 300 s + 3×15 s", now.Sub(acted))
	}
}

func TestOperatorEffectReportPathAfterUnavailableIsUnknown(t *testing.T) {
	now := time.Unix(0, 0)
	o := OperatorEffect{Operator: "scaling", Basis: "b", Direction: LowerIsBetter,
		Report: &ReportRule{Remeasure: time.Second, Samples: 2, Interval: time.Second, ImprovementMin: 0.1, DegradeMin: 0.1, MinSamples: 3},
		Now:    func() time.Time { return now }, Sleep: func(_ context.Context, d time.Duration) { now = now.Add(d) },
		Measure: func(_ context.Context, notBefore time.Time) types.OperatorEffectSample {
			if notBefore.IsZero() {
				v := 10.0
				return types.OperatorEffectSample{Value: &v}
			}
			return types.OperatorEffectSample{UnavailableReason: "metrics gone"}
		}}
	b := o.CaptureBefore(context.Background())
	eff := o.JudgeAfter(context.Background(), b, now)
	if eff.Effect != types.EffectUnknown || eff.Report == nil || eff.Report.Outcome != "unmeasured" || !strings.Contains(eff.Reason, "metrics gone") {
		t.Fatalf("%+v", eff)
	}
}

func TestReportRuleFromEnv(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	r := ReportRuleFromEnv(get)
	if r == nil || r.Remeasure != 300*time.Second || r.ImprovementMin != 0.10 || r.DegradeMin != 0.10 || r.Samples != 4 || r.Interval != 15*time.Second || r.MinSamples != 3 {
		t.Fatalf("defaults %+v", r)
	}
	env["EFFECT_REMEASURE_SECONDS"], env["EFFECT_SAMPLES"] = "120", "6"
	if r := ReportRuleFromEnv(get); r.Remeasure != 120*time.Second || r.Samples != 6 {
		t.Fatalf("overrides %+v", r)
	}
	env["EFFECT_JUDGEMENT"] = "legacy"
	if ReportRuleFromEnv(get) != nil {
		t.Fatal("legacy switch must return nil")
	}
}

func TestMigrationWaitBudgetCoversRemeasure(t *testing.T) {
	s := MigrationClosedLoop{AfterSnapshotWait: 240 * time.Second, Report: DefaultReportRule()}
	if got := s.waitBudget(); got < 300*time.Second+4*15*time.Second {
		t.Fatalf("wait budget %s does not cover 300 s + 4×15 s", got)
	}
}
