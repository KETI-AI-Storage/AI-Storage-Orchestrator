// Package operatorfacade — v2.13 item 7: loadbalance 효과 판정.
//
// 근거: 후보 노드(Ready·스케줄 가능 워커, 정책 엔진 트리거와 같은 집합)의 실측 CPU 사용률(metrics.k8s.io usage ÷
// allocatable, %) 최고-최저 차이(%p). 낮을수록 좋다(편차 해소). before 에서 측정하지 못한 노드는 빼고 그 이름을
// extra.excluded_nodes 에 남긴다(0 으로 넣지 않는다). after 는 before 에서 측정한 같은 노드 전부를, 마지막 이동이
// 끝난 뒤 시작된 측정 구간으로만 잰다 — 한 노드라도 빠지면 비교할 수 없어 UNKNOWN(사유)이다.
package operatorfacade

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

// LoadbalanceEffectBasis 는 loadbalance 효과 판정 근거 이름이다.
const LoadbalanceEffectBasis = "node_cpu_util_spread_points"

// LoadbalanceEffect 는 loadbalance 이동(들)의 효과를 판정한다(controller.LoadbalanceEffectJudge).
type LoadbalanceEffect struct {
	Usage        UsageReader
	Rules        EffectRules
	RulesSource  string
	FullWindow   time.Duration
	MaxWait      time.Duration
	PollInterval time.Duration
	Now          func() time.Time
	Sleep        func(ctx context.Context, d time.Duration)
	// Report 가 있으면 v2.13 보고서 규칙으로 판정한다(nil = legacy).
	Report *ReportRule
}

func (l LoadbalanceEffect) effect(nodes []string) OperatorEffect {
	return OperatorEffect{Operator: "loadbalance", Basis: LoadbalanceEffectBasis, Direction: LowerIsBetter, Scale: EffectScalePoints,
		Rules: l.Rules, RulesSource: l.RulesSource, FullWindow: l.FullWindow, MaxWait: l.MaxWait, PollInterval: l.PollInterval,
		Now: l.Now, Sleep: l.Sleep, Report: l.Report,
		Measure: func(ctx context.Context, notBefore time.Time) types.OperatorEffectSample {
			return l.measure(ctx, nodes, notBefore, true)
		}}
}

// CaptureLoadbalanceBefore 는 첫 이동 직전 후보 노드 CPU 사용률 편차다. 측정 못 한 노드는 빠지고 이름이 남는다.
func (l LoadbalanceEffect) CaptureLoadbalanceBefore(ctx context.Context, nodes []string) types.OperatorEffectSample {
	s := l.measure(ctx, nodes, time.Time{}, false)
	if l.Report != nil { // v2.13: 같은 노드들로 표본 여러 개(표준오차용)
		series := []float64{}
		if s.OK() {
			series = append(series, *s.Value)
		}
		eff := l.effect(measuredNodes(s))
		for len(series) < l.Report.minSamples() && ctx.Err() == nil {
			eff.sleep(ctx, l.Report.interval())
			if x := eff.measure(ctx, time.Time{}); x.OK() {
				series = append(series, *x.Value)
			} else {
				break
			}
		}
		if s.Extra == nil {
			s.Extra = map[string]interface{}{}
		}
		s.Extra[reportBeforeSeriesKey] = series
	}
	if s.MeasuredAt == nil {
		at := l.effect(nodes).now()
		s.MeasuredAt = &at
	}
	return s
}

// JudgeLoadbalance 는 actedAt(마지막 이동 완료) 뒤 전체 구간을 기다려 before 와 같은 노드로 after 를 잰다.
func (l LoadbalanceEffect) JudgeLoadbalance(ctx context.Context, before types.OperatorEffectSample, actedAt time.Time) types.OperatorEffectV1 {
	return l.effect(measuredNodes(before)).JudgeAfter(ctx, before, actedAt)
}

func measuredNodes(s types.OperatorEffectSample) []string {
	if s.Extra == nil {
		return nil
	}
	if v, ok := s.Extra["nodes"].(string); ok && v != "" {
		return strings.Split(v, ",")
	}
	return nil
}

// measure 는 nodes 의 CPU 사용률 편차다. requireAll 이면(after) 한 노드라도 측정 못 하면 측정 불가다.
func (l LoadbalanceEffect) measure(ctx context.Context, nodes []string, notBefore time.Time, requireAll bool) types.OperatorEffectSample {
	sample := types.OperatorEffectSample{Unit: "cpu_util_spread_points", Extra: map[string]interface{}{}}
	if l.Usage == nil {
		sample.UnavailableReason = "metrics.k8s.io reader is not configured"
		return sample
	}
	pct := map[string]float64{}
	var missing, stale []string
	var earliest time.Time
	for _, n := range nodes {
		u, err := l.Usage.NodeUsage(ctx, n)
		if err != nil {
			missing = append(missing, fmt.Sprintf("%s(%v)", n, err))
			continue
		}
		ws := windowStart(u.Timestamp, u.Window)
		if !notBefore.IsZero() && ws.Before(notBefore) {
			stale = append(stale, n)
			continue
		}
		if earliest.IsZero() || ws.Before(earliest) {
			earliest = ws
		}
		pct[n] = u.CPUPercent
	}
	names := make([]string, 0, len(pct))
	for n := range pct {
		names = append(names, n)
	}
	sort.Strings(names)
	per := make([]string, 0, len(names))
	for _, n := range names {
		per = append(per, fmt.Sprintf("%s=%.1f", n, pct[n]))
	}
	sample.Extra["nodes"] = strings.Join(names, ",")
	sample.Extra["node_cpu_util_pct"] = strings.Join(per, ",")
	if len(missing) > 0 {
		sample.Extra["excluded_nodes"] = strings.Join(missing, ",")
	}
	switch {
	case requireAll && len(missing) > 0:
		sample.UnavailableReason = fmt.Sprintf("nodes measured before are not measured now: %s", strings.Join(missing, ","))
		return sample
	case len(stale) > 0:
		sample.UnavailableReason = fmt.Sprintf("nodes whose metrics window started before the last move finished: %s", strings.Join(stale, ","))
		return sample
	case len(pct) < 2:
		sample.UnavailableReason = fmt.Sprintf("CPU spread needs at least 2 measured candidate nodes (measured %d of %d; unmeasured: %s)",
			len(pct), len(nodes), orUnknown(strings.Join(missing, ",")))
		return sample
	}
	hiN, loN := names[0], names[0]
	for _, n := range names {
		if pct[n] > pct[hiN] {
			hiN = n
		}
		if pct[n] < pct[loN] {
			loN = n
		}
	}
	spread := pct[hiN] - pct[loN]
	sample.Value = &spread
	sample.WindowStart = &earliest
	sample.Extra["max_node"], sample.Extra["min_node"] = hiN, loN
	return sample
}
