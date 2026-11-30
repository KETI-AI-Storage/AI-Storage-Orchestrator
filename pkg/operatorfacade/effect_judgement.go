// Package operatorfacade — v2.12 Migration 효과 판정.
//
// 판정 근거는 이동의 원인(trigger)에 맞춘다.
//   - CPU/MEMORY 원인: 소스 노드 자원 해소(metrics.k8s.io 노드 사용률 %p 감소) + 워크로드 진행
//     (원본 파드 CPU 사용량 대비 이동된 파드 CPU 사용량 비 — 진행 속도의 대리 지표).
//   - STORAGE_IO 원인: 워크로드 파드 자신의 read+write bytes/s(io-observer 스냅샷).
//
// 전후 값은 모두 같은 워크로드 파드(원본 파드 UID/이름 → 이동된 output 단계 파드)에서, 이동 뒤
// 시작된 전체 구간(full window)만 쓴다. 판정할 수 없으면 UNKNOWN 과 구체적 사유를 남긴다(값 날조 없음).
package operatorfacade

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/types"
)

const (
	effectBasisResourceRelief = "resource_relief"
	effectBasisIOThroughput   = "io_throughput"
	effectBasisUnmeasured     = "unmeasured"

	paramTriggerResource    = "trigger_resource"
	paramEffectBasis        = "effect_basis"
	paramBeforeSourcePct    = "before_source_pct"
	paramBeforeWorkloadCPUM = "before_workload_cpu_m"
	paramBeforeUsageAt      = "before_usage_at"
	paramBeforeUsageReason  = "before_usage_unavailable"
	paramReliefResource     = "relief_resource"
	// v2.13 item 6: 이동 전 워크로드 처리율·DPE(또는 없는 이유)
	paramBeforeProgressRate    = "before_progress_rate"
	paramBeforeDPE             = "before_dpe"
	paramBeforeProgressReason  = "before_progress_unavailable"
	progressBasisRate          = "progress_rate"
	progressBasisCPUProxy      = "pod_cpu_proxy"
	maxProgressAge             = 2 * time.Minute
	defaultFullWindowMinSecond = 50.0
	defaultReliefMinPoints     = 10.0
	defaultProgressDegradedMax = -0.10
)

// NodeUsage 는 metrics.k8s.io 노드 사용률이다(할당 가능량 대비 %).
type NodeUsage struct {
	CPUPercent    float64
	MemoryPercent float64
	Timestamp     time.Time
	Window        time.Duration
}

// PodUsage 는 metrics.k8s.io 파드 사용량이다.
type PodUsage struct {
	CPUMilli  float64
	Timestamp time.Time
	Window    time.Duration
}

// ProgressReader 는 insight-trace 사이드카가 보낸 파드별 최신 진행 읽기다(v2.13 item 6).
type ProgressReader interface {
	LatestProgress(namespace, pod string) (types.ProgressReading, bool)
}

// UsageReader 는 자원 해소 판정에 쓰는 실측 사용량을 읽는다.
type UsageReader interface {
	NodeUsage(ctx context.Context, node string) (NodeUsage, error)
	PodUsage(ctx context.Context, namespace, pod string) (PodUsage, error)
}

// windowStart 는 관측 구간의 시작 시각이다(Timestamp-Window). Window 가 없으면 Timestamp.
func windowStart(ts time.Time, window time.Duration) time.Time { return ts.Add(-window) }

// effectBasisFor 는 plan 의 원인 자원으로 판정 근거를 고른다. trigger_resource 가 없는 이전 plan 은
// cause 문구에서 추론하고, 그래도 모르면 기존 처리량 판정을 쓴다.
func effectBasisFor(plan *types.ActionPlanV1) (basis, resource, source string) {
	tr := strings.ToUpper(strings.TrimSpace(stringParameter(plan.Parameters, paramTriggerResource)))
	source = "plan.parameters." + paramTriggerResource
	if tr == "" {
		cause := strings.ToUpper(stringParameter(plan.Parameters, "cause"))
		source = "plan.parameters.cause"
		switch {
		case strings.Contains(cause, "STORAGE") || strings.Contains(cause, "I/O") || strings.Contains(cause, " IO"):
			tr = "STORAGE_IO"
		case strings.Contains(cause, "CPU"):
			tr = "CPU"
		case strings.Contains(cause, "MEM"):
			tr = "MEMORY"
		case strings.Contains(cause, "GPU"):
			tr = "GPU"
		}
	}
	switch tr {
	case "CPU":
		return effectBasisResourceRelief, "cpu", source
	case "MEMORY":
		return effectBasisResourceRelief, "memory", source
	case "STORAGE_IO", "STORAGE", "IO":
		return effectBasisIOThroughput, "", source
	case "GPU":
		return effectBasisUnmeasured, "gpu", source
	}
	return effectBasisIOThroughput, "", "default(no trigger resource)"
}

func floatParameter(params map[string]interface{}, key string) (float64, bool) {
	if params == nil {
		return 0, false
	}
	switch v := params[key].(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case string:
		f, err := strconv.ParseFloat(v, 64)
		return f, err == nil
	}
	return 0, false
}

func pctOf(u NodeUsage, resource string) float64 {
	if resource == "memory" {
		return u.MemoryPercent
	}
	return u.CPUPercent
}

// captureBeforeUsage 는 이동 전 소스 노드 사용률과 원본 파드 CPU 사용량을 plan 에 기록한다.
func (s MigrationClosedLoop) captureBeforeUsage(ctx context.Context, plan *types.ActionPlanV1) {
	basis, resource, _ := effectBasisFor(plan)
	if plan.Parameters == nil {
		plan.Parameters = map[string]interface{}{}
	}
	plan.Parameters[paramEffectBasis] = basis
	if basis != effectBasisResourceRelief {
		return
	}
	plan.Parameters[paramReliefResource] = resource
	if s.Usage == nil {
		plan.Parameters[paramBeforeUsageReason] = "usage reader (metrics.k8s.io) is not configured"
		return
	}
	node, err := s.Usage.NodeUsage(ctx, sourceNode(plan))
	if err != nil {
		plan.Parameters[paramBeforeUsageReason] = fmt.Sprintf("source node %s usage unavailable before the move: %v", sourceNode(plan), err)
		return
	}
	pod, err := s.Usage.PodUsage(ctx, plan.Target.Namespace, plan.Target.Name)
	if err != nil {
		plan.Parameters[paramBeforeUsageReason] = fmt.Sprintf("workload pod %s/%s cpu usage unavailable before the move: %v", plan.Target.Namespace, plan.Target.Name, err)
		return
	}
	plan.Parameters[paramBeforeSourcePct] = pctOf(node, resource)
	plan.Parameters[paramBeforeWorkloadCPUM] = pod.CPUMilli
	plan.Parameters[paramBeforeUsageAt] = s.now().UTC().Format(time.RFC3339)
	s.captureBeforeProgress(plan, pod.CPUMilli)
	if s.Report != nil {
		s.captureReportBefore(ctx, plan, resource, pctOf(node, resource), node.Timestamp)
	}
}

// captureBeforeProgress 는 원본 파드의 처리율과 DPE(처리율 / 측정 CPU 코어)를 기록하거나, 없는 이유를 남긴다.
func (s MigrationClosedLoop) captureBeforeProgress(plan *types.ActionPlanV1, cpuMilli float64) {
	if s.Progress == nil {
		plan.Parameters[paramBeforeProgressReason] = "progress reader is not configured"
		return
	}
	r, ok := s.Progress.LatestProgress(plan.Target.Namespace, plan.Target.Name)
	switch {
	case !ok:
		plan.Parameters[paramBeforeProgressReason] = "no progress report from the workload pod's insight-trace sidecar"
	case r.Status != "measured":
		plan.Parameters[paramBeforeProgressReason] = "workload progress unavailable: " + r.Reason
	case s.now().Sub(r.ObservedAt) > maxProgressAge:
		plan.Parameters[paramBeforeProgressReason] = fmt.Sprintf("last progress reading is %s old", s.now().Sub(r.ObservedAt).Round(time.Second))
	default:
		plan.Parameters[paramBeforeProgressRate] = r.RateSamplesPerSec
		if cpuMilli > 0 {
			plan.Parameters[paramBeforeDPE] = r.RateSamplesPerSec / (cpuMilli / 1000)
		}
	}
}

// judgeEffect 는 이동 성공 뒤의 효과를 판정한다. movedAt 은 이동 완료 관측 시각이다.
func (s MigrationClosedLoop) judgeEffect(ctx context.Context, plan *types.ActionPlanV1, startedAt, movedAt time.Time) types.ActionEffect {
	basis := stringParameter(plan.Parameters, paramEffectBasis)
	if basis == "" {
		basis, _, _ = effectBasisFor(plan)
	}
	if s.EffectRules.Version == "" {
		return types.ActionEffect{Classification: "UNKNOWN", Basis: basis, Reason: "효과 판정 규칙 미설정"}
	}
	switch basis {
	case effectBasisResourceRelief:
		if s.Report != nil {
			return s.judgeResourceReliefReport(ctx, plan, movedAt)
		}
		return s.judgeResourceRelief(ctx, plan, movedAt)
	case effectBasisUnmeasured:
		return types.ActionEffect{Classification: "UNKNOWN", Basis: basis,
			Reason: "GPU-triggered migration: source-node GPU relief and workload GPU progress are not measured"}
	default:
		return s.judgeIOThroughput(ctx, plan, startedAt, movedAt)
	}
}

func (s MigrationClosedLoop) waitBudget() time.Duration {
	budget := time.Duration(0)
	if s.AfterSnapshotWait > 0 {
		budget = s.AfterSnapshotWait
	}
	// v2.13 보고서 규칙: 재측정(300초) + 표본 간격 × 표본 수 보다 짧으면 판정 전에 끊긴다.
	if s.Report != nil {
		if need := s.Report.Remeasure + time.Duration(s.Report.samples())*s.Report.interval() + time.Minute; need > budget {
			budget = need
		}
	}
	return budget
}

func (s MigrationClosedLoop) sleep(ctx context.Context) {
	interval := s.PollingInterval
	if interval <= 0 {
		interval = time.Second
	}
	select {
	case <-ctx.Done():
	case <-time.After(interval):
	}
}

// judgeResourceRelief 는 CPU/MEMORY 원인 이동을 소스 노드 해소 + 워크로드 진행으로 판정한다.
func (s MigrationClosedLoop) judgeResourceRelief(ctx context.Context, plan *types.ActionPlanV1, movedAt time.Time) types.ActionEffect {
	resource := stringParameter(plan.Parameters, paramReliefResource)
	if resource == "" {
		resource = "cpu"
	}
	eff := types.ActionEffect{Classification: "UNKNOWN", Basis: effectBasisResourceRelief,
		Source: "metrics.k8s.io node " + resource + " % (source node) + pod cpu usage (workload progress proxy)"}
	if reason := stringParameter(plan.Parameters, paramBeforeUsageReason); reason != "" {
		eff.Reason = reason
		return eff
	}
	beforePct, ok1 := floatParameter(plan.Parameters, paramBeforeSourcePct)
	beforeCPU, ok2 := floatParameter(plan.Parameters, paramBeforeWorkloadCPUM)
	if !ok1 || !ok2 {
		eff.Reason = "before usage was not recorded for this action"
		return eff
	}
	eff.BeforeSourcePct, eff.BeforeWorkloadCPUMilli = &beforePct, &beforeCPU
	if s.Usage == nil {
		eff.Reason = "usage reader (metrics.k8s.io) is not configured"
		return eff
	}
	migrated := stringParameter(plan.Parameters, migratedPodParam)
	if migrated == "" {
		eff.Reason = "migrated pod name is unknown; workload progress after the move cannot be measured"
		return eff
	}
	src := sourceNode(plan)
	deadline := s.now().Add(s.waitBudget())
	var lastErr string
	for {
		node, nerr := s.Usage.NodeUsage(ctx, src)
		pod, perr := s.Usage.PodUsage(ctx, plan.Target.Namespace, migrated)
		switch {
		case nerr != nil:
			lastErr = fmt.Sprintf("source node %s usage unavailable after the move: %v", src, nerr)
		case perr != nil:
			lastErr = fmt.Sprintf("migrated pod %s/%s cpu usage unavailable: %v", plan.Target.Namespace, migrated, perr)
		case windowStart(node.Timestamp, node.Window).Before(movedAt):
			lastErr = fmt.Sprintf("no full metrics window of source node %s after the move (window starts %s, moved %s)", src, windowStart(node.Timestamp, node.Window).Format(time.RFC3339), movedAt.Format(time.RFC3339))
		case windowStart(pod.Timestamp, pod.Window).Before(movedAt):
			lastErr = fmt.Sprintf("no full metrics window of migrated pod %s after the move", migrated)
		default:
			afterPct, afterCPU := pctOf(node, resource), pod.CPUMilli
			eff.AfterSourcePct, eff.AfterWorkloadCPUMilli = &afterPct, &afterCPU
			beforeRate, haveBefore := floatParameter(plan.Parameters, paramBeforeProgressRate)
			if !haveBefore {
				eff.ProgressBasis = progressBasisCPUProxy
				eff.ProgressUnavailableReason = stringParameter(plan.Parameters, paramBeforeProgressReason)
				return classifyResourceRelief(eff, s.EffectRules)
			}
			after, ok, why := s.progressAfter(plan.Target.Namespace, migrated, movedAt)
			if ok {
				eff.ProgressBasis = progressBasisRate
				eff.Source = "metrics.k8s.io node " + resource + " % (source node) + workload progress samples/s (insight-trace)"
				eff.BeforeRate, eff.AfterRate = &beforeRate, &after
				if d, ok := floatParameter(plan.Parameters, paramBeforeDPE); ok {
					eff.BeforeDPE = &d
				}
				if afterCPU > 0 {
					d := after / (afterCPU / 1000)
					eff.AfterDPE = &d
				}
				return classifyResourceRelief(eff, s.EffectRules)
			}
			if !s.now().Before(deadline) || ctx.Err() != nil {
				eff.ProgressBasis = progressBasisCPUProxy
				eff.ProgressUnavailableReason = why
				return classifyResourceRelief(eff, s.EffectRules)
			}
			lastErr = why
		}
		if !s.now().Before(deadline) || ctx.Err() != nil {
			eff.Reason = lastErr + fmt.Sprintf(" (waited %s)", s.waitBudget())
			return eff
		}
		s.sleep(ctx)
	}
}

func classifyResourceRelief(eff types.ActionEffect, rules EffectRules) types.ActionEffect {
	reliefMin := rules.ReliefMinPoints
	if reliefMin <= 0 {
		reliefMin = defaultReliefMinPoints
	}
	degradedMax := rules.ProgressDegradedRatioMax
	if degradedMax >= 0 {
		degradedMax = defaultProgressDegradedMax
	}
	relief := *eff.BeforeSourcePct - *eff.AfterSourcePct
	eff.SourceReliefPoints = &relief
	var progress float64
	switch {
	case eff.ProgressBasis == progressBasisRate && eff.BeforeRate != nil && *eff.BeforeRate > 0:
		progress = *eff.AfterRate / *eff.BeforeRate - 1
	case *eff.BeforeWorkloadCPUMilli <= 0:
		eff.Reason = "workload pod used 0 cpu before the move; progress change is undefined"
		return eff
	default:
		progress = *eff.AfterWorkloadCPUMilli / *eff.BeforeWorkloadCPUMilli - 1
	}
	eff.ProgressDeltaRatio = &progress
	switch {
	case progress <= degradedMax:
		eff.Classification = "DEGRADED"
		eff.Reason = fmt.Sprintf("workload progress fell %.0f%% after the move (threshold %.0f%%)", -progress*100, -degradedMax*100)
	case relief >= reliefMin:
		eff.Classification = "IMPROVED"
		eff.Reason = fmt.Sprintf("source node relieved by %.1f points (>= %.1f) and workload progress %+.0f%%", relief, reliefMin, progress*100)
	default:
		eff.Classification = "NO_EFFECT"
		eff.Reason = fmt.Sprintf("source node relief %.1f points (< %.1f), workload progress %+.0f%%", relief, reliefMin, progress*100)
	}
	return eff
}

// fullWindow 는 스냅샷이 처리량을 가진 전체 구간인지다.
func fullWindow(snap *types.StorageSnapshotV1, min float64) bool {
	if snap == nil || snap.WindowSeconds < min {
		return false
	}
	_, ok := snapshotThroughput(snap)
	return ok
}

// snapshotOfPod 는 스냅샷이 해당 파드(이름 ns/name 또는 UID)의 것인지다.
func snapshotOfPod(snap *types.StorageSnapshotV1, namespace, name, uid string) bool {
	if snap == nil {
		return false
	}
	if uid != "" && snap.Connection != nil && snap.Connection.PodUID == uid {
		return true
	}
	return name != "" && (snap.Pod == namespace+"/"+name || snap.Pod == name)
}

func (s MigrationClosedLoop) fullWindowMin() float64 {
	if s.EffectRules.FullWindowMinSeconds > 0 {
		return s.EffectRules.FullWindowMinSeconds
	}
	return defaultFullWindowMinSecond
}

// judgeIOThroughput 는 워크로드 파드의 read+write bytes/s 를 이동 전(원본 파드)·후(이동된 파드)
// 전체 구간끼리 비교한다.
func (s MigrationClosedLoop) judgeIOThroughput(ctx context.Context, plan *types.ActionPlanV1, startedAt, movedAt time.Time) types.ActionEffect {
	eff := types.ActionEffect{Classification: "UNKNOWN", Basis: effectBasisIOThroughput}
	hs, ok := s.Snapshots.(snapshotHistory)
	if !ok || strings.TrimSpace(plan.TraceID) == "" {
		eff.Reason = "snapshot history by trace is not available"
		return eff
	}
	ns, orig, origUID := plan.Target.Namespace, plan.Target.Name, stringParameter(plan.Parameters, "target_uid")
	migrated := stringParameter(plan.Parameters, migratedPodParam)
	min := s.fullWindowMin()
	pickBefore := func(hist []*types.StorageSnapshotV1) *types.StorageSnapshotV1 {
		var best *types.StorageSnapshotV1
		for _, h := range hist {
			if !snapshotOfPod(h, ns, orig, origUID) || !fullWindow(h, min) || (!startedAt.IsZero() && h.CollectedAt.After(startedAt)) {
				continue
			}
			if best == nil || h.CollectedAt.After(best.CollectedAt) {
				best = h
			}
		}
		return best
	}
	pickAfter := func(hist []*types.StorageSnapshotV1) *types.StorageSnapshotV1 {
		var best *types.StorageSnapshotV1
		for _, h := range hist {
			if migrated == "" || !snapshotOfPod(h, ns, migrated, "") || !fullWindow(h, min) {
				continue
			}
			// 구간 시작이 이동 완료 이후여야 한다(이동 중·직후 부분 구간 제외).
			if h.CollectedAt.Add(-time.Duration(h.WindowSeconds * float64(time.Second))).Before(movedAt) {
				continue
			}
			if best == nil || h.CollectedAt.Before(best.CollectedAt) {
				best = h // 이동 뒤 첫 전체 구간
			}
		}
		return best
	}
	hist, err := hs.ListByTrace(ctx, plan.TraceID)
	if err != nil {
		eff.Reason = "snapshot history read failed: " + err.Error()
		return eff
	}
	before := pickBefore(hist)
	if before == nil {
		eff.Reason = fmt.Sprintf("no full-window (>= %.0fs, throughput available) snapshot of original pod %s/%s before the move", min, ns, orig)
		return eff
	}
	bv, _ := snapshotThroughput(before)
	eff.BeforeThroughputBPS = &bv
	if migrated == "" {
		eff.Reason = "migrated pod name is unknown; after throughput cannot be matched to the workload"
		return eff
	}
	deadline := s.now().Add(s.waitBudget())
	for {
		if after := pickAfter(hist); after != nil {
			av, _ := snapshotThroughput(after)
			eff.AfterThroughputBPS = &av
			eff.Source = "io-observer snapshot read+write bytes/s of the workload pod (" + before.Metrics.ReadThroughputBPS.Source + ")"
			if bv == 0 {
				eff.Reason = fmt.Sprintf("original pod %s/%s did no read/write in its last full window (0 B/s); change ratio is undefined", ns, orig)
				return eff
			}
			delta := (av - bv) / bv
			eff.ThroughputDeltaRatio = &delta
			eff.Classification = "NO_EFFECT"
			if delta >= s.EffectRules.ImprovedThroughputRatioMin {
				eff.Classification = "IMPROVED"
			}
			if delta <= s.EffectRules.DegradedThroughputRatioMax {
				eff.Classification = "DEGRADED"
			}
			return eff
		}
		if !s.now().Before(deadline) || ctx.Err() != nil {
			eff.Reason = fmt.Sprintf("no full-window (>= %.0fs, throughput available) snapshot of migrated pod %s/%s within %s after the move", min, ns, migrated, s.waitBudget())
			return eff
		}
		s.sleep(ctx)
		if hist, err = hs.ListByTrace(ctx, plan.TraceID); err != nil {
			eff.Reason = "snapshot history read failed: " + err.Error()
			return eff
		}
	}
}

// progressAfter 는 옮겨진 파드가 이동 뒤 구간만으로 잰 처리율이다(아니면 기다릴 이유).
func (s MigrationClosedLoop) progressAfter(namespace, pod string, movedAt time.Time) (float64, bool, string) {
	if s.Progress == nil {
		return 0, false, "progress reader is not configured"
	}
	r, ok := s.Progress.LatestProgress(namespace, pod)
	switch {
	case !ok:
		return 0, false, fmt.Sprintf("no progress report from migrated pod %s/%s", namespace, pod)
	case r.Status != "measured":
		return 0, false, "migrated pod progress unavailable: " + r.Reason
	case r.FileTime.Add(-time.Duration(r.WindowSeconds * float64(time.Second))).Before(movedAt):
		return 0, false, "no progress window of the migrated pod fully after the move yet"
	}
	return r.RateSamplesPerSec, true, ""
}
