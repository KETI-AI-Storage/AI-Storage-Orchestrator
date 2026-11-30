package operatorfacade

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type fakePods struct{ pods []corev1.Pod }

func (f *fakePods) RunningWorkloadPods(ctx context.Context, ns, name, kind string) ([]corev1.Pod, error) {
	return f.pods, nil
}

// fakePodUsage 는 파드별 CPU(milli)와 측정 구간 끝(ts)을 돌려준다. 값이 없으면 오류.
type fakePodUsage struct {
	cpu map[string]float64
	ts  func() time.Time
}

func (f *fakePodUsage) NodeUsage(ctx context.Context, node string) (NodeUsage, error) {
	return NodeUsage{}, fmt.Errorf("unused")
}
func (f *fakePodUsage) PodUsage(ctx context.Context, ns, pod string) (PodUsage, error) {
	v, ok := f.cpu[pod]
	if !ok {
		return PodUsage{}, fmt.Errorf("podmetrics %s not found", pod)
	}
	return PodUsage{CPUMilli: v, Timestamp: f.ts(), Window: 15 * time.Second}, nil
}

func runningPod(name, cpuReq, trace string) corev1.Pod {
	p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	c := corev1.Container{Name: "c"}
	if cpuReq != "" {
		c.Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpuReq)}
	}
	p.Spec.Containers = []corev1.Container{c}
	if trace != "" {
		p.Annotations = map[string]string{"keti.apollo/trace-id": trace}
	}
	return p
}

func newScalingEffect(clock *fakeClock, pods *fakePods, usage *fakePodUsage) ScalingEffect {
	usage.ts = clock.now
	return ScalingEffect{Pods: pods, Usage: usage, Rules: EffectRules{ReliefMinPoints: 10}, RulesSource: "test",
		FullWindow: 30 * time.Second, MaxWait: 30 * time.Second, PollInterval: 10 * time.Second, Now: clock.now, Sleep: clock.sleep}
}

func TestScalingBeforeIsMeanPerPodCPUUtilVsRequest(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	pods := &fakePods{pods: []corev1.Pod{runningPod("a", "500m", "tr-1"), runningPod("b", "1", "")}}
	s := newScalingEffect(clock, pods, &fakePodUsage{cpu: map[string]float64{"a": 450, "b": 700}})
	before, trace := s.CaptureScalingBefore(context.Background(), "ns", "w", "deployment", 2)
	if !before.OK() || *before.Value != 80 { // (90% + 70%)/2
		t.Fatalf("got %+v", before)
	}
	if trace != "tr-1" {
		t.Fatalf("trace from pod annotation, got %q", trace)
	}
	if before.Extra["replicas"] != int32(2) || before.Extra["pods_measured"] != 2 {
		t.Fatalf("extra %+v", before.Extra)
	}
}

func TestScalingBeforeUnavailableWhenAPodHasNoRequestOrMetrics(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	s := newScalingEffect(clock, &fakePods{pods: []corev1.Pod{runningPod("a", "500m", ""), runningPod("b", "", "")}},
		&fakePodUsage{cpu: map[string]float64{"a": 450, "b": 700}})
	before, trace := s.CaptureScalingBefore(context.Background(), "ns", "w", "deployment", 2)
	if before.OK() || !strings.Contains(before.UnavailableReason, "cpu request") || trace != "-" {
		t.Fatalf("got %+v trace=%q", before, trace)
	}
	s = newScalingEffect(clock, &fakePods{pods: []corev1.Pod{runningPod("a", "500m", ""), runningPod("b", "1", "")}},
		&fakePodUsage{cpu: map[string]float64{"a": 450}})
	before, _ = s.CaptureScalingBefore(context.Background(), "ns", "w", "deployment", 2)
	if before.OK() || !strings.Contains(before.UnavailableReason, "metrics") {
		t.Fatalf("got %+v", before)
	}
	s = newScalingEffect(clock, &fakePods{}, &fakePodUsage{cpu: map[string]float64{}})
	before, _ = s.CaptureScalingBefore(context.Background(), "ns", "w", "deployment", 1)
	if before.OK() || !strings.Contains(before.UnavailableReason, "no running pods") {
		t.Fatalf("got %+v", before)
	}
}

func TestJudgeScalingUpImprovedAfterFullWindow(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	pods := &fakePods{pods: []corev1.Pod{runningPod("a", "1", "")}}
	usage := &fakePodUsage{cpu: map[string]float64{"a": 900}}
	s := newScalingEffect(clock, pods, usage)
	before, _ := s.CaptureScalingBefore(context.Background(), "ns", "w", "deployment", 1)
	scaledAt := clock.t
	// 스케일 뒤: 파드 2개, 각 45%.
	pods.pods = append(pods.pods, runningPod("b", "1", ""))
	usage.cpu = map[string]float64{"a": 450, "b": 450}
	eff := s.JudgeScaling(context.Background(), "ns", "w", "deployment", before, 1, 2, scaledAt)
	if eff.Effect != types.EffectImproved || eff.Operator != "scaling" || eff.Direction != string(LowerIsBetter) {
		t.Fatalf("got %+v", eff)
	}
	if *eff.After.Value != 45 || eff.After.Extra["replicas"] != int32(2) || eff.Basis != ScalingEffectBasis {
		t.Fatalf("after %+v basis %s", eff.After, eff.Basis)
	}
	if clock.t.Sub(scaledAt) < 30*time.Second {
		t.Fatalf("judged before the full window elapsed")
	}
}

func TestJudgeScalingNewPodWithoutMetricsTimesOutUnknown(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	pods := &fakePods{pods: []corev1.Pod{runningPod("a", "1", "")}}
	usage := &fakePodUsage{cpu: map[string]float64{"a": 900}}
	s := newScalingEffect(clock, pods, usage)
	before, _ := s.CaptureScalingBefore(context.Background(), "ns", "w", "deployment", 1)
	pods.pods = append(pods.pods, runningPod("b", "1", ""))
	eff := s.JudgeScaling(context.Background(), "ns", "w", "deployment", before, 1, 2, clock.t)
	if eff.Effect != types.EffectUnknown || !strings.Contains(eff.Reason, "b") || eff.Verification != types.VerificationUnverified {
		t.Fatalf("got %+v", eff)
	}
}

func TestJudgeScalingDownUsesConsolidationDirection(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)}
	pods := &fakePods{pods: []corev1.Pod{runningPod("a", "1", ""), runningPod("b", "1", "")}}
	usage := &fakePodUsage{cpu: map[string]float64{"a": 200, "b": 200}}
	s := newScalingEffect(clock, pods, usage)
	before, _ := s.CaptureScalingBefore(context.Background(), "ns", "w", "deployment", 2)
	pods.pods = pods.pods[:1]
	usage.cpu = map[string]float64{"a": 400}
	eff := s.JudgeScaling(context.Background(), "ns", "w", "deployment", before, 2, 1, clock.t)
	if eff.Direction != string(HigherIsBetter) || eff.Effect != types.EffectImproved {
		t.Fatalf("got %+v", eff)
	}
}
