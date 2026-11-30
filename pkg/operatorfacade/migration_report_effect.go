package operatorfacade

// v2.13 보고서 효과 판정 — Migration(CPU/MEMORY 원인, 소스 노드 해소).
//
// before 표본: 정책 엔진이 연속 판정 때 잰 소스 노드 사용률(plan before_samples_pct) + 이동 직전 실측 1회. 합이
// MinSamples 에 못 미치면 Interval 간격으로 더 잰다. 비교군: ControlNodes 중 소스·목적지가 아닌 노드의 같은 지표
// (이동 직전 1회, 재측정 때 표본마다 평균). after: 이동 완료 Remeasure(300초) 뒤 Samples 개(Interval 간격), 이동 뒤
// 시작된 측정 구간만. 워크로드 처리율(또는 파드 CPU 대리 지표)이 progress_degraded_ratio_max 이하로 떨어지면 해소와
// 상관없이 DEGRADED 이다(기존 규칙 유지).

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

const (
	paramReportBeforeSeries = "report_before_series_pct"
	paramReportControlNodes = "report_control_nodes"
	paramReportControlPct   = "report_control_before_pct"
	paramPlanBeforeSamples  = "before_samples_pct"
	// v2.13 표본 기록: before 표본·비교군 before 의 측정 시각(RFC3339, 모르면 ""). 판정에는 쓰지 않는다.
	paramReportBeforeSeriesAt = "report_before_series_at"
	paramReportControlAt      = "report_control_before_at"
)

func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func floatList(v interface{}) []float64 {
	var out []float64
	switch x := v.(type) {
	case []float64:
		return append(out, x...)
	case []interface{}:
		for _, e := range x {
			if f, ok := toFloat(e); ok {
				out = append(out, f)
			}
		}
	case string:
		for _, p := range strings.Split(x, ",") {
			if f, err := strconv.ParseFloat(strings.TrimSpace(p), 64); err == nil {
				out = append(out, f)
			}
		}
	}
	return out
}

func toFloat(v interface{}) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	}
	return 0, false
}

func (s MigrationClosedLoop) sleepFor(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// controlNodes 는 소스·목적지를 뺀 비교군 노드다(정렬).
func (s MigrationClosedLoop) controlNodes(ctx context.Context, plan *types.ActionPlanV1) []string {
	if s.ControlNodes == nil {
		return nil
	}
	names, err := s.ControlNodes(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, n := range names {
		if n != "" && n != sourceNode(plan) && n != plan.Target.NodeName {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// captureReportBefore 는 before 표본(정책 엔진 표본 + 이번 실측 + 모자라면 추가)과 비교군 before 를 계획에 남긴다.
// 측정 시각(metrics.k8s.io timestamp)도 같은 순서로 남긴다 — 정책 엔진 표본은 시각을 받지 못해 "" 이다.
func (s MigrationClosedLoop) captureReportBefore(ctx context.Context, plan *types.ActionPlanV1, resource string, current float64, currentAt time.Time) {
	series := floatList(plan.Parameters[paramPlanBeforeSamples])
	at := make([]string, len(series), len(series)+1)
	series = append(series, current)
	at = append(at, rfc3339(currentAt))
	for len(series) < s.Report.minSamples() && ctx.Err() == nil {
		s.sleepFor(ctx, s.Report.interval())
		n, err := s.Usage.NodeUsage(ctx, sourceNode(plan))
		if err != nil {
			break
		}
		series = append(series, pctOf(n, resource))
		at = append(at, rfc3339(n.Timestamp))
	}
	plan.Parameters[paramReportBeforeSeries] = series
	plan.Parameters[paramReportBeforeSeriesAt] = at
	var nodes []string
	ctrl := map[string]interface{}{}
	ctrlAt := map[string]interface{}{}
	for _, n := range s.controlNodes(ctx, plan) {
		if u, err := s.Usage.NodeUsage(ctx, n); err == nil {
			ctrl[n] = pctOf(u, resource)
			ctrlAt[n] = rfc3339(u.Timestamp)
			nodes = append(nodes, n)
		}
	}
	if len(nodes) > 0 {
		plan.Parameters[paramReportControlNodes] = strings.Join(nodes, ",")
		plan.Parameters[paramReportControlPct] = ctrl
		plan.Parameters[paramReportControlAt] = ctrlAt
	}
}

// judgeResourceReliefReport 는 보고서 규칙으로 판정한다.
// reportRuleFor 는 계획의 효과 확인 기준(effect_improvement_min, effect_remeasure_seconds)이 있으면 그것으로 바꾼 규칙이다.
func (s MigrationClosedLoop) reportRuleFor(plan *types.ActionPlanV1) *ReportRule {
	r := *s.Report
	if v, ok := floatParameter(plan.Parameters, "effect_improvement_min"); ok && v >= 0 && v <= 1 {
		r.ImprovementMin = v
	}
	if v, ok := floatParameter(plan.Parameters, "effect_remeasure_seconds"); ok && v >= 0 && v <= 86400 {
		r.Remeasure = time.Duration(v * float64(time.Second))
	}
	return &r
}

func (s MigrationClosedLoop) judgeResourceReliefReport(ctx context.Context, plan *types.ActionPlanV1, movedAt time.Time) types.ActionEffect {
	r := s.reportRuleFor(plan)
	resource := stringParameter(plan.Parameters, paramReliefResource)
	if resource == "" {
		resource = "cpu"
	}
	eff := types.ActionEffect{Classification: "UNKNOWN", Basis: effectBasisResourceRelief,
		Source: "metrics.k8s.io node " + resource + " % (source node, report rule) + workload progress"}
	if reason := stringParameter(plan.Parameters, paramBeforeUsageReason); reason != "" {
		eff.Reason = reason
		eff.Report = r.judgement(JudgeReportEffect(ReportEffectInput{}))
		return eff
	}
	before := floatList(plan.Parameters[paramReportBeforeSeries])
	beforeCPU, okCPU := floatParameter(plan.Parameters, paramBeforeWorkloadCPUM)
	migrated := stringParameter(plan.Parameters, migratedPodParam)
	if len(before) == 0 || !okCPU || migrated == "" || s.Usage == nil {
		eff.Reason = "before samples, workload cpu or migrated pod name missing for the report judgement"
		eff.Report = r.judgement(JudgeReportEffect(ReportEffectInput{Before: before}))
		return eff
	}
	ctrlNodes := strings.Split(stringParameter(plan.Parameters, paramReportControlNodes), ",")
	var ctrlBefore []float64
	var ctrlBeforeAt []time.Time
	ctrlAtMap, _ := plan.Parameters[paramReportControlAt].(map[string]interface{})
	if m, ok := plan.Parameters[paramReportControlPct].(map[string]interface{}); ok {
		for _, n := range ctrlNodes {
			if f, ok := toFloat(m[n]); ok {
				ctrlBefore = append(ctrlBefore, f)
				ctrlBeforeAt = append(ctrlBeforeAt, timeList([]interface{}{ctrlAtMap[n]})[0])
			}
		}
	}
	s.sleepFor(ctx, movedAt.Add(r.Remeasure).Sub(s.now()))
	src := sourceNode(plan)
	var after, ctrlAfter []float64
	var afterAt, ctrlAfterAt []time.Time
	var afterCPU float64
	haveCPU := false
	var why string
	for i := 0; i < r.samples() && ctx.Err() == nil; i++ {
		if i > 0 {
			s.sleepFor(ctx, r.interval())
		}
		n, err := s.Usage.NodeUsage(ctx, src)
		switch {
		case err != nil:
			why = fmt.Sprintf("source node %s usage unavailable after the move: %v", src, err)
			continue
		case windowStart(n.Timestamp, n.Window).Before(movedAt):
			why = fmt.Sprintf("no full metrics window of source node %s after the move", src)
			continue
		}
		after = append(after, pctOf(n, resource))
		afterAt = append(afterAt, n.Timestamp)
		if p, err := s.Usage.PodUsage(ctx, plan.Target.Namespace, migrated); err == nil && !windowStart(p.Timestamp, p.Window).Before(movedAt) {
			afterCPU, haveCPU = p.CPUMilli, true
		}
		if len(ctrlBefore) > 0 {
			sum, k := 0.0, 0
			var latest time.Time // 비교군 평균 표본의 측정 시각 = 가장 늦은 노드 timestamp
			for _, cn := range ctrlNodes {
				if u, err := s.Usage.NodeUsage(ctx, cn); err == nil {
					sum += pctOf(u, resource)
					k++
					if u.Timestamp.After(latest) {
						latest = u.Timestamp
					}
				}
			}
			if k > 0 {
				ctrlAfter = append(ctrlAfter, sum/float64(k))
				ctrlAfterAt = append(ctrlAfterAt, latest)
			}
		}
	}
	in := ReportEffectInput{Before: before, After: after, Direction: LowerIsBetter, ImprovementMin: r.ImprovementMin,
		DegradeMin: r.DegradeMin, MinSamples: r.minSamples(),
		BeforeAt: timeList(plan.Parameters[paramReportBeforeSeriesAt]), AfterAt: afterAt}
	if len(ctrlBefore) > 0 && len(ctrlAfter) > 0 {
		in.ControlBefore, in.ControlAfter, in.ControlName = ctrlBefore, ctrlAfter, "nodes "+strings.Join(ctrlNodes, ",")
		in.ControlBeforeAt, in.ControlAfterAt = ctrlBeforeAt, ctrlAfterAt
	}
	res := JudgeReportEffect(in)
	eff.Report = r.judgement(res)
	eff.BeforeSourcePct, eff.AfterSourcePct = res.MeanBefore, res.MeanAfter
	eff.BeforeWorkloadCPUMilli = &beforeCPU
	if len(after) == 0 {
		eff.Reason = fmt.Sprintf("%s (remeasured %s after the move)", orUnknown(why), r.Remeasure)
		return eff
	}
	if res.MeanBefore != nil && res.MeanAfter != nil {
		relief := *res.MeanBefore - *res.MeanAfter
		eff.SourceReliefPoints = &relief
	}
	// 워크로드 진행: 처리율(있으면) 또는 파드 CPU 대리 지표. 떨어졌으면 실패.
	degradedMax := s.EffectRules.ProgressDegradedRatioMax
	if degradedMax >= 0 {
		degradedMax = defaultProgressDegradedMax
	}
	if haveCPU {
		eff.AfterWorkloadCPUMilli = &afterCPU
	}
	progress, basis, ok := s.reportProgress(plan, migrated, movedAt, beforeCPU, afterCPU, haveCPU, &eff)
	eff.ProgressBasis = basis
	if ok {
		eff.ProgressDeltaRatio = &progress
		if progress <= degradedMax {
			eff.Classification = "DEGRADED"
			eff.Reason = fmt.Sprintf("workload progress fell %.0f%% after the move (threshold %.0f%%); source node %s",
				-progress*100, -degradedMax*100, res.Reason)
			eff.Report.Outcome = ReportOutcome("DEGRADED")
			return eff
		}
	}
	eff.Classification = res.Effect
	eff.Reason = res.Reason
	if ok {
		eff.Reason += fmt.Sprintf("; workload progress %+.0f%% (%s)", progress*100, basis)
	}
	return eff
}

// reportProgress 는 이동 전후 워크로드 진행 변화율이다(처리율 우선, 없으면 파드 CPU 대리 지표).
func (s MigrationClosedLoop) reportProgress(plan *types.ActionPlanV1, migrated string, movedAt time.Time, beforeCPU, afterCPU float64, haveCPU bool, eff *types.ActionEffect) (float64, string, bool) {
	if beforeRate, ok := floatParameter(plan.Parameters, paramBeforeProgressRate); ok && beforeRate > 0 {
		if after, ok, _ := s.progressAfter(plan.Target.Namespace, migrated, movedAt); ok {
			eff.BeforeRate, eff.AfterRate = &beforeRate, &after
			return after/beforeRate - 1, progressBasisRate, true
		}
	}
	if haveCPU && beforeCPU > 0 {
		eff.ProgressUnavailableReason = stringParameter(plan.Parameters, paramBeforeProgressReason)
		return afterCPU/beforeCPU - 1, progressBasisCPUProxy, true
	}
	return 0, progressBasisCPUProxy, false
}
