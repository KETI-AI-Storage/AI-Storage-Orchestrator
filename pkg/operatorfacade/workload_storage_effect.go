// Package operatorfacade — v2.13 bundle 1: caching/provisioning 의 워크로드 스토리지 효과 판정(controller.WorkloadStorageEffectJudge).
//
// 근거(basis=workload_storage_wait_ratio, lower_is_better): 워크로드 trace 의 io-observer 스냅샷 storage_wait_ratio
// (파드 cgroup io.pressure some Δtotal/구간). caching·provisioning 은 스스로 연속 지표를 재지 않으므로(0/1 판정) 이미 있는
// 출처(trace 스냅샷 저장소)만 쓴다. 판정은 보고서 규칙(JudgeReportEffect, ReportRule 의 개선·실패 10 %·±2×SE·최소 표본)이다.
//
//	구간 길이 span = Remeasure + Samples×Interval (기본 300 + 4×15 = 360초).
//	before = collected_at 이 (acted−span, acted] 인 스냅샷(동작 전에 끝난 구간).
//	after  = 구간 시작(collected_at − window_seconds)이 acted 이후이고 collected_at <= acted+span 인 스냅샷(동작 뒤 구간만).
//	acted+span 까지 기다린 뒤 한 번 읽는다. 파드 지정이 있으면 그 파드만, 없으면 trace 의 모든 파드(ExcludePods 제외).
//	값은 availability=available·stale 아님·value 있음만 쓴다. 나머지는 개수를 사유에 남긴다.
//	표본이 없거나 저장소·trace·보고서 규칙이 없으면 UNKNOWN(미측정) — DEGRADED 를 만들지 않는다.
package operatorfacade

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/types"
)

// WorkloadStorageEffectBasis 는 워크로드 스토리지 판정 근거 이름이다.
const WorkloadStorageEffectBasis = "workload_storage_wait_ratio"

// TraceSnapshots 는 trace 의 스냅샷 전체 조회다(ConfigMapSnapshotRepository.ListByTrace).
type TraceSnapshots interface {
	ListByTrace(ctx context.Context, traceID string) ([]*types.StorageSnapshotV1, error)
}

// WorkloadStorageEffect 는 trace 스냅샷으로 동작 전후 storage_wait_ratio 를 판정한다.
type WorkloadStorageEffect struct {
	Snapshots TraceSnapshots
	// Report 는 보고서 규칙(nil = EFFECT_JUDGEMENT=legacy → 판정하지 않음, UNKNOWN + 사유).
	Report *ReportRule
	Now    func() time.Time
	Sleep  func(ctx context.Context, d time.Duration)
}

var _ controller.WorkloadStorageEffectJudge = WorkloadStorageEffect{}

func (w WorkloadStorageEffect) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w WorkloadStorageEffect) sleep(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	if w.Sleep != nil {
		w.Sleep(ctx, d)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func (w WorkloadStorageEffect) unknown(reason string) controller.WorkloadStorageEffect {
	return controller.WorkloadStorageEffect{Effect: types.EffectUnknown, Basis: WorkloadStorageEffectBasis, Reason: "not measured: " + reason}
}

// JudgeWorkloadStorage 는 acted+span 까지 기다린 뒤 trace 스냅샷을 읽어 판정한다(블로킹).
func (w WorkloadStorageEffect) JudgeWorkloadStorage(ctx context.Context, in controller.WorkloadStorageEffectInput) controller.WorkloadStorageEffect {
	r := w.Report
	switch {
	case r == nil:
		return w.unknown("report rule is off (EFFECT_JUDGEMENT=legacy); workload storage effect not judged")
	case w.Snapshots == nil:
		return w.unknown("storage snapshot store is not configured (MIGRATION_CLOSED_LOOP_ENABLED=false)")
	case strings.TrimSpace(in.TraceID) == "" || in.TraceID == "-":
		return w.unknown("no trace id for the workload; its io-observer snapshots cannot be found")
	}
	span := r.Remeasure + time.Duration(r.samples())*r.interval()
	w.sleep(ctx, in.ActedAt.Add(span).Sub(w.now()))
	if ctx.Err() != nil {
		return w.unknown("judgement cancelled before the after-window ended")
	}
	snaps, err := w.Snapshots.ListByTrace(ctx, in.TraceID)
	if err != nil {
		return w.unknown(fmt.Sprintf("snapshots of trace %s unreadable: %v", in.TraceID, err))
	}
	excluded := map[string]bool{}
	for _, p := range in.ExcludePods {
		excluded[p] = true
	}
	var before, after []float64
	var beforeAt, afterAt []time.Time
	skipped := 0
	for _, s := range snaps {
		if s == nil || excluded[s.Pod] || (in.Pod != "" && s.Pod != in.Pod) {
			continue
		}
		start := s.CollectedAt.Add(-time.Duration(s.WindowSeconds * float64(time.Second)))
		isBefore := !s.CollectedAt.After(in.ActedAt) && s.CollectedAt.After(in.ActedAt.Add(-span))
		isAfter := !start.Before(in.ActedAt) && !s.CollectedAt.After(in.ActedAt.Add(span))
		if !isBefore && !isAfter {
			continue
		}
		m := s.Metrics.StorageWaitRatio
		if m.Availability != "available" || m.Value == nil || m.Stale {
			skipped++
			continue
		}
		if isBefore {
			before = append(before, *m.Value)
			beforeAt = append(beforeAt, s.CollectedAt)
		} else {
			after = append(after, *m.Value)
			afterAt = append(afterAt, s.CollectedAt)
		}
	}
	res := JudgeReportEffect(ReportEffectInput{Before: before, After: after, Direction: LowerIsBetter,
		ImprovementMin: r.ImprovementMin, DegradeMin: r.DegradeMin, MinSamples: r.minSamples(), BeforeAt: beforeAt, AfterAt: afterAt})
	scope := "pod " + in.Pod
	if in.Pod == "" {
		scope = "all pods of the trace"
	}
	reason := fmt.Sprintf("%s (storage_wait_ratio, trace %s, %s, windows %s before / after the action, skipped %d unavailable or stale samples)",
		res.Reason, in.TraceID, scope, span, skipped)
	j := r.judgement(res)
	j.Basis = WorkloadStorageEffectBasis
	return controller.WorkloadStorageEffect{Effect: res.Effect, Basis: WorkloadStorageEffectBasis, Reason: reason, Report: j}
}
