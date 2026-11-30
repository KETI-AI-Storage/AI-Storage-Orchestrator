package operatorfacade

// v2.13 보고서 효과 판정(자체점검 보고서 v0.6_2 별첨 3-2 다.):
//   "비교군 변화율로 보정한 기댓값 대비 개선율과 오차 범위(±2×표준 오차)로 성공·실패·판정 보류 구분, 실패 시 롤백",
//   효과 확인 기준(개선 10 %, 300초).
//
//   기댓값 E = mean(before) × (1 + 비교군 변화율), 비교군 변화율 = mean(controlAfter)/mean(controlBefore) − 1
//   (비교군 표본이 없으면 보정하지 않고 control=none 을 남긴다).
//   개선율 g = (E − mean(after))/E (낮을수록 좋은 지표) 또는 (mean(after) − E)/E (높을수록 좋은 지표).
//   SE = sqrt(s_b²/n_b + s_a²/n_a)/E (비교군 보정의 분산은 넣지 않는다 — 근사, 결과에 표기).
//   성공(IMPROVED)  g >= ImprovementMin 이고 g > 2SE
//   실패(DEGRADED)  g <= −DegradeMin 이고 g < −2SE   (크기 조건은 원문에 없는 운영 보완: 개선 기준과 대칭)
//   판정 보류(NO_EFFECT) 그 밖, 또는 표본이 MinSamples 미만
//   측정 불가(UNKNOWN) before·after 중 표본이 하나도 없거나 E = 0
// 판정 이름(IMPROVED/NO_EFFECT/DEGRADED/UNKNOWN)은 바꾸지 않고 Outcome 에 보고서 분류를 함께 적는다.

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// ReportEffectInput 은 한 지표의 전후 표본과 비교군 표본이다.
type ReportEffectInput struct {
	Before, After               []float64
	ControlBefore, ControlAfter []float64
	ControlName                 string // 비교군 설명(예: "nodes w3,w4")
	Direction                   EffectDirection
	ImprovementMin, DegradeMin  float64 // 비율(0.10 = 10 %)
	MinSamples                  int
	// v2.13: 표본별 측정 시각(값과 같은 순서, 선택). 판정에는 쓰지 않고 판정 근거(표본 기록)에만 남긴다.
	BeforeAt, AfterAt               []time.Time
	ControlBeforeAt, ControlAfterAt []time.Time
}

// ReportEffectResult 는 판정과 근거 수치다.
type ReportEffectResult struct {
	Effect, Outcome, Control, Reason string
	G, SE, Expected, ControlRate     *float64
	MeanBefore, MeanAfter            *float64
	NBefore, NAfter                  int
	// 판정에 쓴 원 표본(값 + 측정 시각). 비교군 표본은 보정에 쓰였든 아니든 받은 그대로 남긴다.
	BeforeSamples, AfterSamples               []types.ReportSample
	ControlBeforeSamples, ControlAfterSamples []types.ReportSample
}

func meanVar(xs []float64) (m, v float64) {
	for _, x := range xs {
		m += x
	}
	m /= float64(len(xs))
	if len(xs) > 1 {
		for _, x := range xs {
			v += (x - m) * (x - m)
		}
		v /= float64(len(xs) - 1)
	}
	return m, v
}

func fp(v float64) *float64 { return &v }

// ReportOutcome 은 판정 이름의 보고서 분류다.
func ReportOutcome(effect string) string {
	switch effect {
	case "IMPROVED":
		return "success"
	case "DEGRADED":
		return "failure"
	case "NO_EFFECT":
		return "pending"
	}
	return "unmeasured"
}

// JudgeReportEffect 는 보고서 규칙으로 판정한다(대기·측정 없음, 순수 함수).
func JudgeReportEffect(in ReportEffectInput) ReportEffectResult {
	r := ReportEffectResult{NBefore: len(in.Before), NAfter: len(in.After), Control: "none",
		BeforeSamples: types.NewReportSamples(in.Before, in.BeforeAt), AfterSamples: types.NewReportSamples(in.After, in.AfterAt),
		ControlBeforeSamples: types.NewReportSamples(in.ControlBefore, in.ControlBeforeAt),
		ControlAfterSamples:  types.NewReportSamples(in.ControlAfter, in.ControlAfterAt)}
	finish := func(effect, reason string) ReportEffectResult {
		r.Effect, r.Outcome, r.Reason = effect, ReportOutcome(effect), reason
		return r
	}
	if len(in.Before) == 0 || len(in.After) == 0 {
		return finish("UNKNOWN", fmt.Sprintf("not measured: before %d / after %d samples", len(in.Before), len(in.After)))
	}
	mb, vb := meanVar(in.Before)
	ma, va := meanVar(in.After)
	r.MeanBefore, r.MeanAfter = fp(mb), fp(ma)
	expected := mb
	if len(in.ControlBefore) > 0 && len(in.ControlAfter) > 0 {
		cb, _ := meanVar(in.ControlBefore)
		ca, _ := meanVar(in.ControlAfter)
		if cb != 0 {
			rate := ca/cb - 1
			r.ControlRate = fp(rate)
			expected = mb * (1 + rate)
			r.Control = "measured " + in.ControlName
		} else {
			r.Control = "none (control before mean is 0)"
		}
	} else if len(in.ControlBefore) > 0 || len(in.ControlAfter) > 0 {
		r.Control = "none (control samples incomplete)"
	}
	r.Expected = fp(expected)
	if expected == 0 {
		return finish("UNKNOWN", "expected value is 0: improvement ratio undefined")
	}
	g := (expected - ma) / math.Abs(expected)
	if in.Direction == HigherIsBetter {
		g = (ma - expected) / math.Abs(expected)
	}
	r.G = fp(g)
	min := in.MinSamples
	if min < 2 {
		min = 2
	}
	if len(in.Before) < min || len(in.After) < min {
		return finish("NO_EFFECT", fmt.Sprintf("pending: insufficient samples for the standard error (before %d, after %d, need %d each); g %+.1f%%",
			len(in.Before), len(in.After), min, g*100))
	}
	se := math.Sqrt(vb/float64(len(in.Before))+va/float64(len(in.After))) / math.Abs(expected)
	r.SE = fp(se)
	desc := fmt.Sprintf("g %+.1f%% (expected %.3g, after %.3g, control %s), 2×SE %.1f%%", g*100, expected, ma, r.Control, 2*se*100)
	switch {
	case g >= in.ImprovementMin && g > 2*se:
		return finish("IMPROVED", "success: "+desc+fmt.Sprintf(" — g >= %.0f%% and > 2×SE", in.ImprovementMin*100))
	case g <= -in.DegradeMin && g < -2*se:
		return finish("DEGRADED", "failure: "+desc+fmt.Sprintf(" — g <= -%.0f%% and < -2×SE", in.DegradeMin*100))
	case math.Abs(g) <= 2*se:
		return finish("NO_EFFECT", "pending: "+desc+" — within ±2×SE")
	default:
		return finish("NO_EFFECT", "pending: "+desc+fmt.Sprintf(" — outside ±2×SE but |g| below %.0f%%", in.ImprovementMin*100))
	}
}

// ReportRule 은 operator 효과 판정을 보고서 규칙으로 할 때의 설정이다(nil = legacy 판정).
type ReportRule struct {
	Remeasure      time.Duration // 동작 완료 뒤 재측정까지(보고서 300초)
	Samples        int           // 재측정 표본 수(기본 4)
	Interval       time.Duration // 표본 간격(기본 15초)
	ImprovementMin float64       // 보고서 개선 10 %
	DegradeMin     float64       // 실패 크기 조건 10 %(운영 보완)
	MinSamples     int           // 표준오차에 필요한 최소 표본(기본 3)
}

// DefaultReportRule 은 보고서 값이다(효과 확인 기준 개선 10 %, 300초).
func DefaultReportRule() *ReportRule {
	return &ReportRule{Remeasure: 300 * time.Second, Samples: 4, Interval: 15 * time.Second, ImprovementMin: 0.10, DegradeMin: 0.10, MinSamples: 3}
}

func (r *ReportRule) samples() int {
	if r.Samples > 0 {
		return r.Samples
	}
	return 4
}

func (r *ReportRule) interval() time.Duration {
	if r.Interval > 0 {
		return r.Interval
	}
	return 15 * time.Second
}

func (r *ReportRule) minSamples() int {
	if r.MinSamples > 0 {
		return r.MinSamples
	}
	return 3
}

// judgement 는 결과를 API 형식으로 옮긴다.
func (r *ReportRule) judgement(res ReportEffectResult) *types.ReportJudgement {
	return &types.ReportJudgement{Outcome: res.Outcome, ImprovementRatio: res.G, StandardError: res.SE, Expected: res.Expected,
		MeanBefore: res.MeanBefore, MeanAfter: res.MeanAfter, ControlRate: res.ControlRate, Control: res.Control,
		SamplesBefore: res.NBefore, SamplesAfter: res.NAfter, ImprovementMin: r.ImprovementMin, DegradeMin: r.DegradeMin,
		RemeasureAfterSeconds: int(r.Remeasure / time.Second),
		BeforeSamples:         res.BeforeSamples, AfterSamples: res.AfterSamples,
		ControlBeforeSamples: res.ControlBeforeSamples, ControlAfterSamples: res.ControlAfterSamples}
}

const (
	reportBeforeSeriesKey = "report_before_series"
	// reportBeforeTimesKey 는 report_before_series 와 같은 순서의 측정 시각이다(v2.13 표본 기록).
	reportBeforeTimesKey = "report_before_series_at"
)

// captureReportBefore 는 동작 직전 표본 minSamples 개(interval 간격)를 잰다. 마지막 실측 표본을 before 로, 실측값 전부를
// Extra[report_before_series] 로, 그 측정 시각을 Extra[report_before_series_at] 로 남긴다.
func (o OperatorEffect) captureReportBefore(ctx context.Context) types.OperatorEffectSample {
	var last types.OperatorEffectSample
	var series []float64
	var at []time.Time
	n := o.Report.minSamples()
	for i := 0; i < n; i++ {
		if i > 0 {
			o.sleep(ctx, o.Report.interval())
		}
		s := o.measure(ctx, time.Time{})
		if s.OK() {
			series = append(series, *s.Value)
			at = append(at, sampleTime(s))
			last = s
		} else if !last.OK() {
			last = s
		}
	}
	if last.Extra == nil {
		last.Extra = map[string]interface{}{}
	}
	last.Extra[reportBeforeSeriesKey] = series
	last.Extra[reportBeforeTimesKey] = at
	return last
}

// sampleTime 은 표본의 측정 시각이다(없으면 0).
func sampleTime(s types.OperatorEffectSample) time.Time {
	if s.MeasuredAt != nil {
		return *s.MeasuredAt
	}
	return time.Time{}
}

// beforeTimes 는 before 표본의 측정 시각이다(beforeSeries 와 같은 순서, 모르면 빈 값).
func beforeTimes(before types.OperatorEffectSample) []time.Time {
	if _, ok := before.Extra[reportBeforeSeriesKey].([]float64); ok {
		return timeList(before.Extra[reportBeforeTimesKey])
	}
	if before.OK() {
		return []time.Time{sampleTime(before)}
	}
	return nil
}

// timeList 는 []time.Time 또는 RFC3339 문자열 목록(JSON 저장소를 거친 계획 파라미터)을 읽는다. 읽지 못한 칸은 0 이다.
func timeList(v interface{}) []time.Time {
	parse := func(x interface{}) time.Time {
		switch t := x.(type) {
		case time.Time:
			return t
		case string:
			if p, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(t)); err == nil {
				return p
			}
		}
		return time.Time{}
	}
	var out []time.Time
	switch x := v.(type) {
	case []time.Time:
		return append(out, x...)
	case []string:
		for _, e := range x {
			out = append(out, parse(e))
		}
	case []interface{}:
		for _, e := range x {
			out = append(out, parse(e))
		}
	}
	return out
}

func beforeSeries(before types.OperatorEffectSample) []float64 {
	if s, ok := before.Extra[reportBeforeSeriesKey].([]float64); ok && len(s) > 0 {
		return s
	}
	if before.OK() {
		return []float64{*before.Value}
	}
	return nil
}

// judgeReport 는 동작 완료 뒤 Remeasure 를 기다리고 표본을 모아 보고서 규칙으로 판정한다.
func (o OperatorEffect) judgeReport(ctx context.Context, before types.OperatorEffectSample, actedAt time.Time) types.OperatorEffectV1 {
	r := o.Report
	bs := beforeSeries(before)
	if len(bs) == 0 {
		res := JudgeReportEffect(ReportEffectInput{Direction: o.Direction, ImprovementMin: r.ImprovementMin, DegradeMin: r.DegradeMin, MinSamples: r.minSamples()})
		eff := o.unknown(before, types.OperatorEffectSample{UnavailableReason: "not measured (before unavailable)"}, "before unavailable: "+orUnknown(before.UnavailableReason))
		eff.Report = r.judgement(res)
		return o.stamp(eff, actedAt)
	}
	o.sleep(ctx, actedAt.Add(r.Remeasure).Sub(o.now()))
	var as []float64
	var asAt []time.Time
	var last types.OperatorEffectSample
	var why string
	for i := 0; i < r.samples() && ctx.Err() == nil; i++ {
		if i > 0 {
			o.sleep(ctx, r.interval())
		}
		s := o.measure(ctx, actedAt)
		if s.OK() {
			as = append(as, *s.Value)
			asAt = append(asAt, sampleTime(s))
			last = s
		} else {
			why = s.UnavailableReason
			if !last.OK() {
				last = s
			}
		}
	}
	res := JudgeReportEffect(ReportEffectInput{Before: bs, After: as, Direction: o.Direction,
		ImprovementMin: r.ImprovementMin, DegradeMin: r.DegradeMin, MinSamples: r.minSamples(),
		BeforeAt: beforeTimes(before), AfterAt: asAt})
	eff := o.base(before, last)
	eff.Effect, eff.Reason = res.Effect, res.Reason
	if res.Effect == types.EffectUnknown {
		eff.Verification = types.VerificationUnverified
		if len(as) == 0 {
			eff.Reason = fmt.Sprintf("after unavailable: %s (remeasured %s after the action)", orUnknown(why), r.Remeasure)
		}
	} else {
		eff.Verification = types.VerificationVerified
	}
	eff.Gain = res.G
	im := r.ImprovementMin
	eff.Threshold = &im
	eff.Report = r.judgement(res)
	return o.stamp(eff, actedAt)
}

// ReportRuleFromEnv 는 효과 판정 방식을 읽는다. EFFECT_JUDGEMENT=legacy 면 nil(예전 판정), 그 밖(기본 report)은 보고서
// 규칙: EFFECT_REMEASURE_SECONDS(300), EFFECT_IMPROVEMENT_MIN(0.10), EFFECT_DEGRADE_MIN(0.10), EFFECT_SAMPLES(4),
// EFFECT_SAMPLE_INTERVAL_SECONDS(15), EFFECT_MIN_SAMPLES(3).
func ReportRuleFromEnv(getenv func(string) string) *ReportRule {
	if strings.EqualFold(strings.TrimSpace(getenv("EFFECT_JUDGEMENT")), "legacy") {
		return nil
	}
	r := DefaultReportRule()
	num := func(k string, lo, hi float64) (float64, bool) {
		v, err := strconv.ParseFloat(strings.TrimSpace(getenv(k)), 64)
		return v, err == nil && v >= lo && v <= hi
	}
	if v, ok := num("EFFECT_REMEASURE_SECONDS", 0, 86400); ok {
		r.Remeasure = time.Duration(v * float64(time.Second))
	}
	if v, ok := num("EFFECT_IMPROVEMENT_MIN", 0, 1); ok {
		r.ImprovementMin = v
	}
	if v, ok := num("EFFECT_DEGRADE_MIN", 0, 1); ok {
		r.DegradeMin = v
	}
	if v, ok := num("EFFECT_SAMPLES", 1, 100); ok {
		r.Samples = int(v)
	}
	if v, ok := num("EFFECT_SAMPLE_INTERVAL_SECONDS", 1, 3600); ok {
		r.Interval = time.Duration(v * float64(time.Second))
	}
	if v, ok := num("EFFECT_MIN_SAMPLES", 2, 100); ok {
		r.MinSamples = int(v)
	}
	return r
}
