// Package operatorfacade — v2.13 item 7: preemption 효과 판정.
//
// 근거(basis=beneficiary_scheduled, higher_is_better, 0/1): 선점의 목적은 Pending 수혜 파드를 스케줄시키는 것이다.
//   - before: 수혜 파드가 아직 스케줄되지 않음(spec.nodeName 비어 있고 PodScheduled!=True) = 0, 이미 스케줄됨 = 1.
//     PodScheduled=False 의 lastTransitionTime·reason·message 를 Extra 로 남긴다. 파드를 읽지 못하면 미측정.
//   - after: 첫 퇴거 시각부터 Window(기본 180s) 안에서 PollInterval 마다 수혜 파드를 다시 읽는다. 스케줄되면 즉시 1.
//   - 분류(before=0 일 때):
//     IMPROVED  = 구간 안에 수혜 파드가 스케줄됨(PodScheduled=True 또는 spec.nodeName 설정).
//     DEGRADED  = 구간 끝까지 Pending 이고, 퇴거한 파드 중 어느 것도 되돌아오지 않음(같은 controller owner UID 의
//     다른 파드가 없음 — bare 파드는 항상 "돌아오지 않음"). 퇴거로 작업만 잃고 얻은 것이 없다.
//     NO_EFFECT = 구간 끝까지 Pending 이지만 퇴거 파드 중 하나 이상이 controller 로 재생성됨(워크로드는 복구, 얻은 것 없음).
//     UNKNOWN   = before 미측정·before 가 이미 스케줄됨·수혜 파드가 구간 중 삭제됨·재생성 여부를 읽지 못함·수혜 파드 미지정.
//
// 실측 해제량: 판정 시점의 대상 노드 라이브 파드 목록에서 퇴거 파드 UID 가 없거나 종료 phase(Succeeded/Failed)면
// "할당 해제"로 보고 그 파드의 요청량(cpu·memory·gpu)을 더한다. 아직 노드에 남은(Terminating 포함) 파드는 StillAllocated.
package operatorfacade

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/client-go/kubernetes"
)

// PreemptionEffectBasis 는 preemption 효과 판정 근거 이름이다.
const PreemptionEffectBasis = "beneficiary_scheduled"

const (
	defaultPreemptionEffectWindow = 180 * time.Second
	defaultPreemptionPollInterval = 5 * time.Second
)

// PreemptionPodReader 는 판정에 필요한 라이브 파드 조회다.
type PreemptionPodReader interface {
	GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error)
	ListNodePods(ctx context.Context, node string) ([]corev1.Pod, error)
	ListNamespacePods(ctx context.Context, namespace string) ([]corev1.Pod, error)
}

// KubePreemptionPods 는 kube API 로 파드를 읽는다.
type KubePreemptionPods struct{ Kube kubernetes.Interface }

func (k KubePreemptionPods) GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	if k.Kube == nil {
		return nil, fmt.Errorf("kubernetes client is not configured")
	}
	return k.Kube.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (k KubePreemptionPods) ListNodePods(ctx context.Context, node string) ([]corev1.Pod, error) {
	if k.Kube == nil {
		return nil, fmt.Errorf("kubernetes client is not configured")
	}
	l, err := k.Kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("spec.nodeName", node).String()})
	if err != nil {
		return nil, err
	}
	// fake clientset 은 fieldSelector 를 적용하지 않으므로 여기서도 거른다.
	out := make([]corev1.Pod, 0, len(l.Items))
	for _, p := range l.Items {
		if p.Spec.NodeName == node {
			out = append(out, p)
		}
	}
	return out, nil
}

func (k KubePreemptionPods) ListNamespacePods(ctx context.Context, namespace string) ([]corev1.Pod, error) {
	if k.Kube == nil {
		return nil, fmt.Errorf("kubernetes client is not configured")
	}
	l, err := k.Kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

// PreemptionEffect 는 선점 한 건의 효과 판정기다.
type PreemptionEffect struct {
	Pods PreemptionPodReader
	// Window 는 첫 퇴거 뒤 수혜 파드 스케줄을 기다리는 최대 시간(0 이면 180s).
	Window       time.Duration
	PollInterval time.Duration
	Now          func() time.Time
	Sleep        func(ctx context.Context, d time.Duration)
}

// PreemptionEffectInput 은 판정 입력이다(controller 와 같은 타입). Evicted 는 퇴거에 성공한 파드만이다.
type PreemptionEffectInput = controller.PreemptionEffectInput

var _ controller.PreemptionEffectJudge = PreemptionEffect{}

func (p PreemptionEffect) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p PreemptionEffect) sleep(ctx context.Context, d time.Duration) {
	if p.Sleep != nil {
		p.Sleep(ctx, d)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func (p PreemptionEffect) window() time.Duration {
	if p.Window > 0 {
		return p.Window
	}
	return defaultPreemptionEffectWindow
}

func (p PreemptionEffect) poll() time.Duration {
	if p.PollInterval > 0 {
		return p.PollInterval
	}
	return defaultPreemptionPollInterval
}

func podScheduled(pod *corev1.Pod) bool {
	if pod.Spec.NodeName != "" {
		return true
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// beneficiarySample 은 수혜 파드 스케줄 여부 한 번 측정이다(파드가 없으면 found=false).
func (p PreemptionEffect) beneficiarySample(ctx context.Context, ns, name string) (s types.OperatorEffectSample, trace string, found bool) {
	at := p.now()
	s = types.OperatorEffectSample{Unit: "scheduled (1=yes, 0=no)", MeasuredAt: &at, Extra: map[string]interface{}{}}
	trace = "-"
	if p.Pods == nil {
		s.UnavailableReason = "pod reader is not configured"
		return s, trace, false
	}
	pod, err := p.Pods.GetPod(ctx, ns, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			s.UnavailableReason = fmt.Sprintf("beneficiary pod %s/%s no longer exists", ns, name)
		} else {
			s.UnavailableReason = fmt.Sprintf("beneficiary pod %s/%s: %v", ns, name, err)
		}
		return s, trace, false
	}
	if t := strings.TrimSpace(pod.Annotations[TraceIDAnnotation]); t != "" {
		trace = t
	}
	v := 0.0
	if podScheduled(pod) {
		v = 1
		s.Extra["node"] = pod.Spec.NodeName
	}
	s.Extra["phase"] = string(pod.Status.Phase)
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			s.Extra["unschedulable_since"] = c.LastTransitionTime.UTC().Format(time.RFC3339)
			s.Extra["scheduler_reason"] = c.Reason
			s.Extra["scheduler_message"] = c.Message
		}
	}
	s.Value = &v
	return s, trace, true
}

// CaptureBeneficiary 는 퇴거 직전 수혜 파드 상태(0=Pending, 1=이미 스케줄)와 trace id 다.
func (p PreemptionEffect) CaptureBeneficiary(ctx context.Context, namespace, name string) (types.OperatorEffectSample, string) {
	s, trace, _ := p.beneficiarySample(ctx, namespace, name)
	return s, trace
}

func (p PreemptionEffect) base(before, after types.OperatorEffectSample, actedAt time.Time) types.OperatorEffectV1 {
	b, a := before, after
	judged := p.now()
	eff := types.OperatorEffectV1{Operator: "preemption", Basis: PreemptionEffectBasis, Direction: string(HigherIsBetter),
		Scale: "binary", Before: &b, After: &a, JudgedAt: &judged, Verification: types.VerificationUnverified}
	if !actedAt.IsZero() {
		t := actedAt
		eff.ActedAt = &t
	}
	return eff
}

// JudgePreemption 은 퇴거 뒤 수혜 파드가 Window 안에 스케줄되는지 판정하고 대상 노드의 실측 해제량을 돌려준다(블로킹).
func (p PreemptionEffect) JudgePreemption(ctx context.Context, in PreemptionEffectInput) (types.OperatorEffectV1, types.MeasuredFreedRequests) {
	if in.BeneficiaryName == "" {
		freed := p.waitFreed(ctx, in)
		eff := p.base(in.Before, types.OperatorEffectSample{UnavailableReason: "no beneficiary pod"}, in.ActedAt)
		eff.Effect, eff.Reason = types.EffectUnknown, "no beneficiary pod named in the preemption request; scheduling effect not judged (freed requests measured only)"
		return eff, freed
	}
	if !in.Before.OK() {
		eff := p.base(in.Before, types.OperatorEffectSample{UnavailableReason: "not measured (before unavailable)"}, in.ActedAt)
		eff.Effect, eff.Reason = types.EffectUnknown, "before unavailable: "+orUnknown(in.Before.UnavailableReason)
		return eff, p.measureFreed(ctx, in.NodeName, in.Evicted)
	}
	if *in.Before.Value >= 1 {
		eff := p.base(in.Before, in.Before, in.ActedAt)
		eff.Effect, eff.Reason = types.EffectUnknown, fmt.Sprintf("beneficiary %s/%s was already scheduled before the eviction; the eviction cannot be credited", in.BeneficiaryNamespace, in.BeneficiaryName)
		return eff, p.measureFreed(ctx, in.NodeName, in.Evicted)
	}
	deadline := in.ActedAt.Add(p.window())
	var after types.OperatorEffectSample
	var found bool
	for {
		after, _, found = p.beneficiarySample(ctx, in.BeneficiaryNamespace, in.BeneficiaryName)
		if !found || (after.OK() && *after.Value >= 1) || !p.now().Before(deadline) || ctx.Err() != nil {
			break
		}
		p.sleep(ctx, p.poll())
	}
	freed := p.measureFreed(ctx, in.NodeName, in.Evicted)
	eff := p.base(in.Before, after, in.ActedAt)
	waited := p.now().Sub(in.ActedAt).Round(time.Second)
	since := fmt.Sprint(in.Before.Extra["unschedulable_since"])
	switch {
	case !found || !after.OK():
		eff.Effect, eff.Reason = types.EffectUnknown, "after unavailable: "+orUnknown(after.UnavailableReason)
	case *after.Value >= 1:
		g := 1.0
		eff.Gain = &g
		eff.Effect, eff.Verification = types.EffectImproved, types.VerificationVerified
		eff.Reason = fmt.Sprintf("beneficiary %s/%s scheduled on %v within %s of the first eviction (Unschedulable since %s); %d pod(s) evicted",
			in.BeneficiaryNamespace, in.BeneficiaryName, after.Extra["node"], waited, since, len(in.Evicted))
	default:
		back, why := p.comeback(ctx, in.Evicted)
		if why != "" {
			eff.Effect, eff.Reason = types.EffectUnknown, fmt.Sprintf("beneficiary still Pending after %s; whether the evicted workloads came back is unobservable: %s", waited, why)
			break
		}
		g := 0.0
		eff.Gain, eff.Verification = &g, types.VerificationVerified
		if len(back) == 0 {
			eff.Effect = types.EffectDegraded
			eff.Reason = fmt.Sprintf("beneficiary %s/%s still Pending after %s (Unschedulable since %s); %d pod(s) evicted and none came back (no replacement with the same controller owner)",
				in.BeneficiaryNamespace, in.BeneficiaryName, waited, since, len(in.Evicted))
		} else {
			eff.Effect = types.EffectNoEffect
			eff.Reason = fmt.Sprintf("beneficiary %s/%s still Pending after %s (Unschedulable since %s); %d/%d evicted workload(s) came back (recreated by their controller: %s)",
				in.BeneficiaryNamespace, in.BeneficiaryName, waited, since, len(back), len(in.Evicted), strings.Join(back, ","))
		}
	}
	return eff, freed
}

// waitFreed 는 수혜 파드가 없을 때 퇴거 파드가 노드에서 빠질 때까지(최대 Window) 기다려 해제량을 잰다.
func (p PreemptionEffect) waitFreed(ctx context.Context, in PreemptionEffectInput) types.MeasuredFreedRequests {
	deadline := in.ActedAt.Add(p.window())
	for {
		f := p.measureFreed(ctx, in.NodeName, in.Evicted)
		if f.Availability != "available" || len(f.StillAllocated) == 0 || !p.now().Before(deadline) || ctx.Err() != nil {
			return f
		}
		p.sleep(ctx, p.poll())
	}
}

// comeback 은 퇴거 파드 중 같은 controller owner UID 의 다른(종료되지 않은) 파드가 있는 것(ns/name)이다.
func (p PreemptionEffect) comeback(ctx context.Context, evicted []types.PreemptedPodInfo) ([]string, string) {
	var back []string
	cache := map[string][]corev1.Pod{}
	for _, e := range evicted {
		if e.OwnerUID == "" {
			continue // bare 파드는 재생성되지 않는다
		}
		pods, ok := cache[e.PodNamespace]
		if !ok {
			l, err := p.Pods.ListNamespacePods(ctx, e.PodNamespace)
			if err != nil {
				return nil, fmt.Sprintf("list pods in %s: %v", e.PodNamespace, err)
			}
			pods, cache[e.PodNamespace] = l, l
		}
		for i := range pods {
			q := &pods[i]
			ref := metav1.GetControllerOf(q)
			if ref == nil || string(ref.UID) != e.OwnerUID || string(q.UID) == e.UID || q.DeletionTimestamp != nil ||
				q.Status.Phase == corev1.PodSucceeded || q.Status.Phase == corev1.PodFailed {
				continue
			}
			back = append(back, e.PodNamespace+"/"+e.PodName)
			break
		}
	}
	return back, ""
}

func quantityMilli(s string) int64 {
	if strings.TrimSpace(s) == "" {
		return 0
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0
	}
	return q.MilliValue()
}

func quantityValue(s string) int64 {
	if strings.TrimSpace(s) == "" {
		return 0
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0
	}
	return q.Value()
}

// measureFreed 는 대상 노드 라이브 파드 목록에서 퇴거 파드의 할당 해제 여부를 확인해 해제 요청량을 더한다.
func (p PreemptionEffect) measureFreed(ctx context.Context, node string, evicted []types.PreemptedPodInfo) types.MeasuredFreedRequests {
	at := p.now()
	out := types.MeasuredFreedRequests{MeasuredAt: &at}
	if p.Pods == nil {
		out.Availability, out.Reason = "unavailable", "pod reader is not configured"
		return out
	}
	pods, err := p.Pods.ListNodePods(ctx, node)
	if err != nil {
		out.Availability, out.Reason = "unavailable", fmt.Sprintf("list pods on node %s: %v", node, err)
		return out
	}
	allocated := map[string]bool{}
	for _, q := range pods {
		if q.Status.Phase == corev1.PodSucceeded || q.Status.Phase == corev1.PodFailed {
			continue
		}
		allocated[string(q.UID)] = true
	}
	for _, e := range evicted {
		id := e.PodNamespace + "/" + e.PodName
		if e.UID == "" {
			out.Availability, out.Reason = "unavailable", fmt.Sprintf("evicted pod %s has no recorded UID; cannot tell it from a recreated pod", id)
			return out
		}
		if allocated[e.UID] {
			out.StillAllocated = append(out.StillAllocated, id)
			continue
		}
		out.Gone = append(out.Gone, id)
		out.CPUMilli += quantityMilli(e.RequestsReleased.CPU)
		out.MemoryBytes += quantityValue(e.RequestsReleased.Memory)
		out.GPU += e.RequestsReleased.GPU
	}
	sort.Strings(out.Gone)
	sort.Strings(out.StillAllocated)
	out.Availability = "available"
	out.CPU = resource.NewMilliQuantity(out.CPUMilli, resource.DecimalSI).String()
	out.Memory = resource.NewQuantity(out.MemoryBytes, resource.BinarySI).String()
	out.Reason = fmt.Sprintf("requests of evicted pods no longer allocated on %s (live pod list at %s): %d gone, %d still allocated",
		node, at.UTC().Format(time.RFC3339), len(out.Gone), len(out.StillAllocated))
	return out
}
