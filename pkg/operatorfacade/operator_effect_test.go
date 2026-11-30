package operatorfacade

import (
	"context"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

func val(v float64) *float64 { return &v }

// fakeClock 은 Sleep 이 시간을 앞당기는 테스트용 시계다.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }
func (c *fakeClock) sleep(ctx context.Context, d time.Duration) {
	if ctx.Err() == nil {
		c.t = c.t.Add(d)
	}
}

func newEffect(clock *fakeClock, measure EffectMeasureFunc, dir EffectDirection) OperatorEffect {
	return OperatorEffect{Operator: "scaling", Basis: "per_pod_cpu_util_pct", Direction: dir, Scale: EffectScalePoints,
		Rules: EffectRules{ReliefMinPoints: 10, FullWindowMinSeconds: 60}, Measure: measure,
		PollInterval: 10 * time.Second, Now: clock.now, Sleep: clock.sleep}
}

func TestClassifyOperatorEffectPointsLowerIsBetter(t *testing.T) {
	cases := []struct {
		before, after float64
		want          string
	}{{90, 60, types.EffectImproved}, {90, 85, types.EffectNoEffect}, {60, 75, types.EffectDegraded}, {90, 80, types.EffectImproved}}
	for _, c := range cases {
		e := OperatorEffect{Operator: "scaling", Basis: "b", Direction: LowerIsBetter, Scale: EffectScalePoints, Rules: EffectRules{ReliefMinPoints: 10}}
		got := e.Classify(types.OperatorEffectSample{Value: val(c.before)}, types.OperatorEffectSample{Value: val(c.after)})
		if got.Effect != c.want {
			t.Fatalf("before=%v after=%v: got %s want %s (%s)", c.before, c.after, got.Effect, c.want, got.Reason)
		}
		if got.Verification != types.VerificationVerified || got.Gain == nil || got.Reason == "" {
			t.Fatalf("measured judgement must be verified with gain and reason: %+v", got)
		}
	}
}

func TestClassifyOperatorEffectHigherIsBetterAndRatio(t *testing.T) {
	e := OperatorEffect{Operator: "caching", Basis: "read_bps", Direction: HigherIsBetter, Scale: EffectScaleRatio,
		Rules: EffectRules{Version: "v1", ImprovedThroughputRatioMin: 0.1, DegradedThroughputRatioMax: -0.1}}
	if got := e.Classify(types.OperatorEffectSample{Value: val(100)}, types.OperatorEffectSample{Value: val(130)}); got.Effect != types.EffectImproved {
		t.Fatalf("got %s", got.Effect)
	}
	if got := e.Classify(types.OperatorEffectSample{Value: val(100)}, types.OperatorEffectSample{Value: val(80)}); got.Effect != types.EffectDegraded {
		t.Fatalf("got %s", got.Effect)
	}
	if got := e.Classify(types.OperatorEffectSample{Value: val(0)}, types.OperatorEffectSample{Value: val(80)}); got.Effect != types.EffectUnknown || !strings.Contains(got.Reason, "0") {
		t.Fatalf("before 0 must be UNKNOWN with reason, got %+v", got)
	}
	e.Rules = EffectRules{}
	if got := e.Classify(types.OperatorEffectSample{Value: val(100)}, types.OperatorEffectSample{Value: val(130)}); got.Effect != types.EffectUnknown || got.Reason == "" {
		t.Fatalf("ratio scale without rules must be UNKNOWN, got %+v", got)
	}
}

func TestClassifyOperatorEffectUnmeasuredIsUnknownWithReason(t *testing.T) {
	e := OperatorEffect{Operator: "scaling", Basis: "b", Direction: LowerIsBetter, Scale: EffectScalePoints}
	got := e.Classify(types.OperatorEffectSample{UnavailableReason: "pod p has no cpu request"}, types.OperatorEffectSample{Value: val(1)})
	if got.Effect != types.EffectUnknown || got.Verification != types.VerificationUnverified || !strings.Contains(got.Reason, "no cpu request") {
		t.Fatalf("got %+v", got)
	}
	if got.Gain != nil {
		t.Fatalf("no gain may be invented")
	}
}

// after 값은 동작 뒤 전체 구간(full_window_min_seconds)을 기다린 뒤, 동작 이후에 시작된 측정 구간만 쓴다.
func TestJudgeAfterWaitsFullWindowAndRejectsWindowsStartingBeforeAction(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	acted := clock.t
	var calls []time.Time
	measure := func(ctx context.Context, notBefore time.Time) types.OperatorEffectSample {
		calls = append(calls, clock.t)
		if !notBefore.Equal(acted) {
			t.Fatalf("after measurement must be bounded by the action time")
		}
		// 첫 호출의 측정 구간은 동작 전에 시작(거부), 두 번째부터는 동작 뒤.
		ws := clock.t.Add(-90 * time.Second)
		if len(calls) > 1 {
			ws = acted.Add(time.Second)
		}
		return types.OperatorEffectSample{Value: val(50), WindowStart: &ws}
	}
	e := newEffect(clock, measure, LowerIsBetter)
	got := e.JudgeAfter(context.Background(), types.OperatorEffectSample{Value: val(90)}, acted)
	if len(calls) < 2 || calls[0].Sub(acted) < 60*time.Second {
		t.Fatalf("first after measurement must wait the full window, calls=%v", calls)
	}
	if got.Effect != types.EffectImproved || got.JudgedAt == nil || got.ActedAt == nil {
		t.Fatalf("got %+v", got)
	}
}

func TestJudgeAfterTimesOutToUnknownWithLastReason(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	measure := func(ctx context.Context, notBefore time.Time) types.OperatorEffectSample {
		return types.OperatorEffectSample{UnavailableReason: "pod new-1 has no metrics yet"}
	}
	e := newEffect(clock, measure, LowerIsBetter)
	e.MaxWait = 30 * time.Second
	got := e.JudgeAfter(context.Background(), types.OperatorEffectSample{Value: val(90)}, clock.t)
	if got.Effect != types.EffectUnknown || !strings.Contains(got.Reason, "no metrics yet") || got.After == nil || got.After.Value != nil {
		t.Fatalf("got %+v", got)
	}
}

func TestJudgeAfterDoesNotWaitWhenBeforeUnmeasured(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	start := clock.t
	e := newEffect(clock, func(context.Context, time.Time) types.OperatorEffectSample {
		t.Fatalf("after must not be measured when before is unavailable")
		return types.OperatorEffectSample{}
	}, LowerIsBetter)
	got := e.JudgeAfter(context.Background(), types.OperatorEffectSample{UnavailableReason: "no running pods"}, start)
	if got.Effect != types.EffectUnknown || !strings.Contains(got.Reason, "before") || !clock.t.Equal(start) {
		t.Fatalf("got %+v", got)
	}
}

func TestJudgeAfterCancelledIsUnknown(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	e := newEffect(clock, func(context.Context, time.Time) types.OperatorEffectSample {
		return types.OperatorEffectSample{Value: val(1)}
	}, LowerIsBetter)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := e.JudgeAfter(ctx, types.OperatorEffectSample{Value: val(90)}, clock.t)
	if got.Effect != types.EffectUnknown || !strings.Contains(got.Reason, "cancel") {
		t.Fatalf("got %+v", got)
	}
}

func TestOperatorEffectFullWindowDefaultsFromRules(t *testing.T) {
	if d := (OperatorEffect{Rules: EffectRules{FullWindowMinSeconds: 120}}).fullWindow(); d != 120*time.Second {
		t.Fatalf("got %s", d)
	}
	if d := (OperatorEffect{FullWindow: time.Second, Rules: EffectRules{FullWindowMinSeconds: 120}}).fullWindow(); d != time.Second {
		t.Fatalf("override must win, got %s", d)
	}
	if d := (OperatorEffect{}).fullWindow(); d != 50*time.Second {
		t.Fatalf("default got %s", d)
	}
}
