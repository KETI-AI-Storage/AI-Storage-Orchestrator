// Package operatorfacade — v2.13 item 7: scaling(autoscaler) 효과 판정.
//
// 근거: Deployment/StatefulSet 의 Running 파드별 CPU 사용량(metrics.k8s.io) ÷ CPU request(%)의 평균.
// 한 파드라도 CPU request 나 metrics 가 없으면 그 근거는 측정 불가(UNKNOWN + 사유)이다 —
// 일부 파드만으로 평균을 만들지 않는다. after 는 스케일 뒤 전체 구간이 지난 다음, 모든 파드의
// 측정 구간이 스케일 이후에 시작됐을 때만 쓴다.
//
// 방향: scale-up 은 파드당 사용률이 낮아질수록 좋다(부하 해소, migration relief 와 같은 %p 규칙).
// scale-down 은 파드당 사용률이 높아질수록 좋다(통합) — 같은 %p 임계값을 반대 방향으로 쓴다.
package operatorfacade

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
)

// ScalingEffectBasis 는 scaling 효과 판정 근거 이름이다.
const ScalingEffectBasis = "per_pod_cpu_util_vs_request_pct"

// TraceIDAnnotation 은 워크로드 파드의 trace id 어노테이션이다.
const TraceIDAnnotation = "keti.apollo/trace-id"

// WorkloadPodSource 는 워크로드의 Running 파드를 돌려준다.
type WorkloadPodSource interface {
	RunningWorkloadPods(ctx context.Context, namespace, name, kind string) ([]corev1.Pod, error)
}

// KubeWorkloadPods 는 k8s.Client 의 워크로드 해석(selector)으로 Running 파드를 읽는다.
type KubeWorkloadPods struct{ Client *k8s.Client }

func (k KubeWorkloadPods) RunningWorkloadPods(ctx context.Context, namespace, name, kind string) ([]corev1.Pod, error) {
	if k.Client == nil {
		return nil, fmt.Errorf("kubernetes client is not configured")
	}
	target, err := k.Client.ResolveWorkloadTarget(ctx, namespace, name, kind, k8s.PolicyTypeAutoscaling, "", false)
	if err != nil {
		return nil, err
	}
	return target.RunningPods, nil
}

// ScalingEffect 는 autoscaler 의 replicas 변경 한 건을 판정한다.
type ScalingEffect struct {
	Pods         WorkloadPodSource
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

func (s ScalingEffect) effect(namespace, name, kind string, replicas int32, dir EffectDirection) OperatorEffect {
	return OperatorEffect{Operator: "scaling", Basis: ScalingEffectBasis, Direction: dir, Scale: EffectScalePoints,
		Rules: s.Rules, RulesSource: s.RulesSource, FullWindow: s.FullWindow, MaxWait: s.MaxWait, PollInterval: s.PollInterval,
		Now: s.Now, Sleep: s.Sleep, Report: s.Report,
		Measure: func(ctx context.Context, notBefore time.Time) types.OperatorEffectSample {
			sample, _ := s.measure(ctx, namespace, name, kind, replicas, notBefore)
			return sample
		}}
}

// CaptureScalingBefore 는 스케일 직전 파드당 CPU 사용률과 trace id(없으면 "-")를 돌려준다.
func (s ScalingEffect) CaptureScalingBefore(ctx context.Context, namespace, name, kind string, replicas int32) (types.OperatorEffectSample, string) {
	sample, trace := s.measure(ctx, namespace, name, kind, replicas, time.Time{})
	if s.Report != nil { // v2.13: 보고서 규칙은 동작 직전 표본 여러 개(표준오차용)
		sample = s.effect(namespace, name, kind, replicas, LowerIsBetter).CaptureBefore(ctx)
	}
	if sample.MeasuredAt == nil {
		at := s.effect(namespace, name, kind, replicas, LowerIsBetter).now()
		sample.MeasuredAt = &at
	}
	return sample, trace
}

// JudgeScaling 은 scaledAt 뒤 전체 구간을 기다려 after 를 측정하고 분류한다.
func (s ScalingEffect) JudgeScaling(ctx context.Context, namespace, name, kind string, before types.OperatorEffectSample, replicasBefore, replicasAfter int32, scaledAt time.Time) types.OperatorEffectV1 {
	dir := LowerIsBetter
	if replicasAfter < replicasBefore {
		dir = HigherIsBetter
	}
	return s.effect(namespace, name, kind, replicasAfter, dir).JudgeAfter(ctx, before, scaledAt)
}

func (s ScalingEffect) measure(ctx context.Context, namespace, name, kind string, replicas int32, notBefore time.Time) (types.OperatorEffectSample, string) {
	sample := types.OperatorEffectSample{Unit: "percent_of_cpu_request", Extra: map[string]interface{}{"replicas": replicas}}
	trace := "-"
	if s.Pods == nil || s.Usage == nil {
		sample.UnavailableReason = "workload pod source or metrics.k8s.io reader is not configured"
		return sample, trace
	}
	pods, err := s.Pods.RunningWorkloadPods(ctx, namespace, name, kind)
	if err != nil {
		sample.UnavailableReason = fmt.Sprintf("workload %s/%s pods: %v", namespace, name, err)
		return sample, trace
	}
	running := make([]corev1.Pod, 0, len(pods))
	for _, p := range pods {
		if p.Status.Phase == corev1.PodRunning && p.DeletionTimestamp == nil {
			running = append(running, p)
		}
	}
	sort.Slice(running, func(i, j int) bool { return running[i].Name < running[j].Name })
	for _, p := range running {
		if t := strings.TrimSpace(p.Annotations[TraceIDAnnotation]); t != "" {
			trace = t
			break
		}
	}
	sample.Extra["running_pods"] = len(running)
	if len(running) == 0 {
		sample.UnavailableReason = fmt.Sprintf("workload %s/%s has no running pods", namespace, name)
		return sample, trace
	}
	var noRequest, noMetrics, staleWindow []string
	var sumPct, usageM, requestM float64
	var earliest time.Time
	for _, p := range running {
		req, _ := podRequests(&p)
		if req <= 0 {
			noRequest = append(noRequest, p.Name)
			continue
		}
		u, err := s.Usage.PodUsage(ctx, namespace, p.Name)
		if err != nil {
			noMetrics = append(noMetrics, p.Name)
			continue
		}
		ws := windowStart(u.Timestamp, u.Window)
		if !notBefore.IsZero() && ws.Before(notBefore) {
			staleWindow = append(staleWindow, p.Name)
			continue
		}
		if earliest.IsZero() || ws.Before(earliest) {
			earliest = ws
		}
		sumPct += u.CPUMilli / float64(req) * 100
		usageM += u.CPUMilli
		requestM += float64(req)
	}
	measured := len(running) - len(noRequest) - len(noMetrics) - len(staleWindow)
	sample.Extra["pods_measured"] = measured
	switch {
	case len(noRequest) > 0:
		sample.UnavailableReason = fmt.Sprintf("pods without a cpu request (utilization vs request undefined): %s", strings.Join(noRequest, ","))
	case len(noMetrics) > 0:
		sample.UnavailableReason = fmt.Sprintf("pods without metrics.k8s.io metrics: %s", strings.Join(noMetrics, ","))
	case len(staleWindow) > 0:
		sample.UnavailableReason = fmt.Sprintf("pods whose metrics window started before the scale event: %s", strings.Join(staleWindow, ","))
	}
	if sample.UnavailableReason != "" {
		return sample, trace
	}
	mean := sumPct / float64(measured)
	sample.Value = &mean
	sample.WindowStart = &earliest
	sample.Extra["cpu_usage_m_total"] = usageM
	sample.Extra["cpu_request_m_total"] = requestM
	return sample, trace
}
