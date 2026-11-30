// Package operatorfacade — v2.13 item 7: operator 공통 효과 판정.
//
// migration v2.12 판정과 같은 규칙을 operator(scaling/loadbalance/caching/provisioning/preemption)에
// 재사용한다:
//   - before 는 동작 직전 실측, after 는 동작 뒤 전체 구간(full_window_min_seconds)을 기다린 다음
//     동작 이후에 시작된 측정 구간에서만 얻는다.
//   - 실측하지 못하면 UNKNOWN + 구체적 사유 + verification=unverified (값을 만들지 않는다).
//   - points(%p 차이)는 relief_min_points, ratio(변화율)는 improved/degraded ratio 규칙을 쓴다.
package operatorfacade

import (
	"context"
	"fmt"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// EffectDirection 은 측정값이 낮을수록 좋은지 높을수록 좋은지다.
type EffectDirection string

const (
	LowerIsBetter  EffectDirection = "lower_is_better"
	HigherIsBetter EffectDirection = "higher_is_better"
)

// EffectScale 은 전후 비교 방식이다.
type EffectScale string

const (
	EffectScalePoints EffectScale = "points" // after-before (%p), 임계값 relief_min_points
	EffectScaleRatio  EffectScale = "ratio"  // (after-before)/before, 임계값 improved/degraded ratio
)

const defaultEffectPollInterval = 5 * time.Second

// EffectMeasureFunc 는 판정 근거 한 번 측정이다. notBefore 가 0 이 아니면 그 시각 이후에 시작된
// 측정 구간만 유효하다(after 측정). 측정하지 못하면 Value=nil + UnavailableReason 을 돌려준다.
type EffectMeasureFunc func(ctx context.Context, notBefore time.Time) types.OperatorEffectSample

// OperatorEffect 는 한 operator 동작의 효과 판정기다.
type OperatorEffect struct {
	Operator  string
	Basis     string
	Direction EffectDirection
	Scale     EffectScale
	Rules     EffectRules
	// RulesSource 는 규칙 출처(파일 경로 또는 "builtin defaults")다. 결과에 그대로 남긴다.
	RulesSource string
	Measure     EffectMeasureFunc
	// FullWindow 는 after 구간 길이 재정의(테스트용). 0 이면 rules.full_window_min_seconds(없으면 50s).
	FullWindow time.Duration
	// MaxWait 는 전체 구간 뒤 유효한 after 측정을 더 기다리는 최대 시간. 0 이면 FullWindow 와 같다.
	MaxWait      time.Duration
	PollInterval time.Duration
	Now          func() time.Time
	Sleep        func(ctx context.Context, d time.Duration)
	// Report 가 있으면 v2.13 보고서 규칙(300초 재측정·표본·±2×SE)으로 판정한다(nil = legacy).
	Report *ReportRule
}

func (o OperatorEffect) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o OperatorEffect) sleep(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	if o.Sleep != nil {
		o.Sleep(ctx, d)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func (o OperatorEffect) fullWindow() time.Duration {
	if o.FullWindow > 0 {
		return o.FullWindow
	}
	if o.Rules.FullWindowMinSeconds > 0 {
		return time.Duration(o.Rules.FullWindowMinSeconds * float64(time.Second))
	}
	return time.Duration(defaultFullWindowMinSecond * float64(time.Second))
}

func (o OperatorEffect) maxWait() time.Duration {
	if o.MaxWait > 0 {
		return o.MaxWait
	}
	return o.fullWindow()
}

func (o OperatorEffect) pollInterval() time.Duration {
	if o.PollInterval > 0 {
		return o.PollInterval
	}
	return defaultEffectPollInterval
}

// CaptureBefore 는 동작 직전 실측이다.
func (o OperatorEffect) CaptureBefore(ctx context.Context) types.OperatorEffectSample {
	if o.Report != nil {
		return o.captureReportBefore(ctx)
	}
	s := o.measure(ctx, time.Time{})
	return s
}

func (o OperatorEffect) measure(ctx context.Context, notBefore time.Time) types.OperatorEffectSample {
	if o.Measure == nil {
		return types.OperatorEffectSample{UnavailableReason: "no measurement configured for " + o.Basis}
	}
	s := o.Measure(ctx, notBefore)
	if s.MeasuredAt == nil {
		at := o.now()
		s.MeasuredAt = &at
	}
	if s.OK() && !notBefore.IsZero() && s.WindowStart != nil && s.WindowStart.Before(notBefore) {
		reason := fmt.Sprintf("measurement window starts %s, before the action at %s (no full after-window yet)",
			s.WindowStart.UTC().Format(time.RFC3339), notBefore.UTC().Format(time.RFC3339))
		return types.OperatorEffectSample{Unit: s.Unit, MeasuredAt: s.MeasuredAt, WindowStart: s.WindowStart, UnavailableReason: reason, Extra: s.Extra}
	}
	return s
}

// JudgeAfter 는 actedAt 이후 전체 구간을 기다린 뒤 after 를 측정해 before 와 비교한다.
// before 가 미측정이면 기다리지 않고 UNKNOWN 이다.
func (o OperatorEffect) JudgeAfter(ctx context.Context, before types.OperatorEffectSample, actedAt time.Time) types.OperatorEffectV1 {
	if o.Report != nil {
		return o.judgeReport(ctx, before, actedAt)
	}
	if !before.OK() {
		eff := o.unknown(before, types.OperatorEffectSample{UnavailableReason: "not measured (before unavailable)"},
			"before unavailable: "+orUnknown(before.UnavailableReason))
		return o.stamp(eff, actedAt)
	}
	window := o.fullWindow()
	o.sleep(ctx, actedAt.Add(window).Sub(o.now()))
	deadline := actedAt.Add(window + o.maxWait())
	var after types.OperatorEffectSample
	for {
		if ctx.Err() != nil {
			after.UnavailableReason = "effect judgement cancelled before a full after-window was measured"
			return o.stamp(o.unknown(before, after, after.UnavailableReason), actedAt)
		}
		after = o.measure(ctx, actedAt)
		if after.OK() {
			return o.stamp(o.Classify(before, after), actedAt)
		}
		if !o.now().Before(deadline) {
			reason := fmt.Sprintf("after unavailable: %s (waited %s after the action)", orUnknown(after.UnavailableReason), o.now().Sub(actedAt).Round(time.Second))
			return o.stamp(o.unknown(before, after, reason), actedAt)
		}
		o.sleep(ctx, o.pollInterval())
	}
}

func orUnknown(s string) string {
	if s == "" {
		return "reason not reported"
	}
	return s
}

func (o OperatorEffect) stamp(eff types.OperatorEffectV1, actedAt time.Time) types.OperatorEffectV1 {
	judged := o.now()
	eff.JudgedAt = &judged
	if !actedAt.IsZero() {
		a := actedAt
		eff.ActedAt = &a
	}
	return eff
}

func (o OperatorEffect) base(before, after types.OperatorEffectSample) types.OperatorEffectV1 {
	b, a := before, after
	scale := o.Scale
	if scale == "" {
		scale = EffectScalePoints
	}
	return types.OperatorEffectV1{Operator: o.Operator, Basis: o.Basis, Direction: string(o.Direction), Scale: string(scale),
		Before: &b, After: &a, RulesSource: o.RulesSource}
}

func (o OperatorEffect) unknown(before, after types.OperatorEffectSample, reason string) types.OperatorEffectV1 {
	eff := o.base(before, after)
	eff.Effect, eff.Verification, eff.Reason = types.EffectUnknown, types.VerificationUnverified, reason
	return eff
}

// Classify 는 실측 before/after 를 규칙으로 분류한다(대기 없음).
func (o OperatorEffect) Classify(before, after types.OperatorEffectSample) types.OperatorEffectV1 {
	switch {
	case !before.OK():
		return o.unknown(before, after, "before unavailable: "+orUnknown(before.UnavailableReason))
	case !after.OK():
		return o.unknown(before, after, "after unavailable: "+orUnknown(after.UnavailableReason))
	}
	eff := o.base(before, after)
	b, a := *before.Value, *after.Value
	sign := 1.0
	if o.Direction == LowerIsBetter {
		sign = -1.0
	}
	var gain, improvedMin, degradedMax float64
	var unit string
	if o.Scale == EffectScaleRatio {
		if o.Rules.Version == "" || o.Rules.ImprovedThroughputRatioMin <= 0 || o.Rules.DegradedThroughputRatioMax >= 0 {
			return o.unknown(before, after, "effect rules (improved/degraded ratio) not configured")
		}
		if b == 0 {
			return o.unknown(before, after, "before value is 0; change ratio is undefined")
		}
		gain = sign * (a - b) / b
		improvedMin, degradedMax, unit = o.Rules.ImprovedThroughputRatioMin, o.Rules.DegradedThroughputRatioMax, "ratio"
	} else {
		reliefMin := o.Rules.ReliefMinPoints
		if reliefMin <= 0 {
			reliefMin = defaultReliefMinPoints
		}
		gain = sign * (a - b)
		improvedMin, degradedMax, unit = reliefMin, -reliefMin, "points"
	}
	eff.Gain, eff.Threshold = &gain, &improvedMin
	eff.Verification = types.VerificationVerified
	desc := fmt.Sprintf("%s %.1f -> %.1f (%s, gain %+.3g %s", o.Basis, b, a, o.Direction, gain, unit)
	switch {
	case gain >= improvedMin:
		eff.Effect = types.EffectImproved
		eff.Reason = fmt.Sprintf("%s >= %.3g)", desc, improvedMin)
	case gain <= degradedMax:
		eff.Effect = types.EffectDegraded
		eff.Reason = fmt.Sprintf("%s <= %.3g)", desc, degradedMax)
	default:
		eff.Effect = types.EffectNoEffect
		eff.Reason = fmt.Sprintf("%s within (%.3g, %.3g))", desc, degradedMax, improvedMin)
	}
	return eff
}
