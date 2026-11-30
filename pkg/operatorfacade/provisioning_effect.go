// Package operatorfacade — v2.13 item 7: provisioning 효과 판정.
//
// 근거(basis=blocked_workload_unblocked, higher_is_better, 0/1): 프로비저닝의 목적은 없는 claim 때문에 Pending 인
// 워크로드 파드를 풀어 주는 것이다.
//   - before: PVC 를 만들기 직전 그 파드 상태. 스케줄 안 됨(spec.nodeName 비어 있고 PodScheduled!=True) = 0, 이미 스케줄 = 1.
//     claim 이름, blocked_since(PodScheduled=False lastTransitionTime, 없으면 파드 생성 시각), scheduler reason/message 를
//     Extra 로 남긴다. 파드를 읽지 못하면 미측정.
//   - after: PVC Bound 시각(ActedAt)부터 Window(기본 180s) 안에서 PollInterval 마다 파드와 claim 을 다시 읽는다.
//     파드가 스케줄되면 즉시 1(phase·node·pvc_phase 기록).
//   - 분류(before=0 일 때):
//     IMPROVED  = claim Bound 이고 구간 안에 파드가 스케줄됨(Running 여부는 Extra.phase 로 남김).
//     NO_EFFECT = claim Bound 인데 구간 끝까지 파드가 Pending — 다른 이유(현재 scheduler 메시지를 사유에 적음).
//     DEGRADED  = 이 판정은 쓰지 않는다(0/1). v2.13 bundle 1: PROVISIONING_ROLLBACK_ENABLED=true 면 워크로드 스토리지 판정
//                 (workload_storage_effect.go, trace storage_wait_ratio 전후·보고서 규칙)이 덧붙고 그 DEGRADED 가 효과가 된다.
//     UNKNOWN   = before 미측정 · before 가 이미 스케줄됨 · 파드가 구간 중 삭제됨 · claim 을 읽지 못했거나 Bound 가 아님.
package operatorfacade

import (
	"context"
	"fmt"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// ProvisioningEffectBasis 는 provisioning 효과 판정 근거 이름이다.
const ProvisioningEffectBasis = "blocked_workload_unblocked"

const (
	defaultProvisioningEffectWindow = 180 * time.Second
	defaultProvisioningPollInterval = 5 * time.Second
)

// ProvisioningReads 는 판정에 필요한 라이브 파드·PVC 조회다.
type ProvisioningReads interface {
	GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error)
	GetPVC(ctx context.Context, namespace, name string) (*corev1.PersistentVolumeClaim, error)
}

// KubeProvisioningReads 는 kube API 로 파드·PVC 를 읽는다.
type KubeProvisioningReads struct{ Kube kubernetes.Interface }

func (k KubeProvisioningReads) GetPod(ctx context.Context, namespace, name string) (*corev1.Pod, error) {
	if k.Kube == nil {
		return nil, fmt.Errorf("kubernetes client is not configured")
	}
	return k.Kube.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (k KubeProvisioningReads) GetPVC(ctx context.Context, namespace, name string) (*corev1.PersistentVolumeClaim, error) {
	if k.Kube == nil {
		return nil, fmt.Errorf("kubernetes client is not configured")
	}
	return k.Kube.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, name, metav1.GetOptions{})
}

// ProvisioningEffect 는 프로비저닝 한 건의 효과 판정기다.
type ProvisioningEffect struct {
	Reads ProvisioningReads
	// Window 는 PVC Bound 뒤 파드 스케줄을 기다리는 최대 시간(0 이면 180s).
	Window       time.Duration
	PollInterval time.Duration
	Now          func() time.Time
	Sleep        func(ctx context.Context, d time.Duration)
}

var _ controller.ProvisioningEffectJudge = ProvisioningEffect{}

func (p ProvisioningEffect) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p ProvisioningEffect) sleep(ctx context.Context, d time.Duration) {
	if p.Sleep != nil {
		p.Sleep(ctx, d)
		return
	}
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func (p ProvisioningEffect) window() time.Duration {
	if p.Window > 0 {
		return p.Window
	}
	return defaultProvisioningEffectWindow
}

func (p ProvisioningEffect) poll() time.Duration {
	if p.PollInterval > 0 {
		return p.PollInterval
	}
	return defaultProvisioningPollInterval
}

// podSample 은 파드 스케줄 여부 한 번 측정이다(found=false 면 파드가 없거나 읽지 못함).
func (p ProvisioningEffect) podSample(ctx context.Context, ns, name, claim string) (s types.OperatorEffectSample, trace string, found bool) {
	at := p.now()
	s = types.OperatorEffectSample{Unit: "scheduled (1=yes, 0=no)", MeasuredAt: &at, Extra: map[string]interface{}{"claim": claim}}
	trace = "-"
	if p.Reads == nil {
		s.UnavailableReason = "pod reader is not configured"
		return s, trace, false
	}
	pod, err := p.Reads.GetPod(ctx, ns, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			s.UnavailableReason = fmt.Sprintf("workload pod %s/%s no longer exists", ns, name)
		} else {
			s.UnavailableReason = fmt.Sprintf("workload pod %s/%s: %v", ns, name, err)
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
	since := pod.CreationTimestamp.Time
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			since = c.LastTransitionTime.Time
			s.Extra["scheduler_reason"] = c.Reason
			s.Extra["scheduler_message"] = c.Message
		}
	}
	if v == 0 && !since.IsZero() {
		s.Extra["blocked_since"] = since.UTC().Format(time.RFC3339)
	}
	s.Value = &v
	return s, trace, true
}

// CaptureBlocked 는 PVC 를 만들기 직전 워크로드 파드 상태(0=Pending, 1=이미 스케줄)와 trace id 다.
func (p ProvisioningEffect) CaptureBlocked(ctx context.Context, namespace, pod, claim string) (types.OperatorEffectSample, string) {
	s, trace, _ := p.podSample(ctx, namespace, pod, claim)
	return s, trace
}

// claimPhase 는 claim 의 현재 phase 다(읽지 못하면 "" + 사유).
func (p ProvisioningEffect) claimPhase(ctx context.Context, ns, claim string) (string, string) {
	if p.Reads == nil {
		return "", "pvc reader is not configured"
	}
	pvc, err := p.Reads.GetPVC(ctx, ns, claim)
	if err != nil {
		return "", fmt.Sprintf("claim %s/%s: %v", ns, claim, err)
	}
	return string(pvc.Status.Phase), ""
}

func (p ProvisioningEffect) base(before, after types.OperatorEffectSample, actedAt time.Time) types.OperatorEffectV1 {
	b, a := before, after
	judged := p.now()
	eff := types.OperatorEffectV1{Operator: "provisioning", Basis: ProvisioningEffectBasis, Direction: string(HigherIsBetter),
		Scale: "binary", Before: &b, After: &a, JudgedAt: &judged, Verification: types.VerificationUnverified}
	if !actedAt.IsZero() {
		t := actedAt
		eff.ActedAt = &t
	}
	return eff
}

// JudgeProvisioning 은 PVC Bound 뒤 워크로드 파드가 Window 안에 스케줄되는지 판정한다(블로킹).
func (p ProvisioningEffect) JudgeProvisioning(ctx context.Context, in controller.ProvisioningEffectInput) types.OperatorEffectV1 {
	id := in.Namespace + "/" + in.PodName
	if !in.Before.OK() {
		eff := p.base(in.Before, types.OperatorEffectSample{UnavailableReason: "not measured (before unavailable)"}, in.ActedAt)
		eff.Effect, eff.Reason = types.EffectUnknown, "before unavailable: "+orUnknown(in.Before.UnavailableReason)
		return eff
	}
	if *in.Before.Value >= 1 {
		eff := p.base(in.Before, in.Before, in.ActedAt)
		eff.Effect, eff.Reason = types.EffectUnknown, fmt.Sprintf("workload pod %s was already scheduled before claim %s was provisioned; the provisioning cannot be credited", id, in.ClaimName)
		return eff
	}
	deadline := in.ActedAt.Add(p.window())
	var after types.OperatorEffectSample
	var found bool
	for {
		after, _, found = p.podSample(ctx, in.Namespace, in.PodName, in.ClaimName)
		if !found || (after.OK() && *after.Value >= 1) || !p.now().Before(deadline) || ctx.Err() != nil {
			break
		}
		p.sleep(ctx, p.poll())
	}
	phase, why := p.claimPhase(ctx, in.Namespace, in.ClaimName)
	if after.Extra != nil && phase != "" {
		after.Extra["pvc_phase"] = phase
	}
	eff := p.base(in.Before, after, in.ActedAt)
	waited := p.now().Sub(in.ActedAt).Round(time.Second)
	since := fmt.Sprint(in.Before.Extra["blocked_since"])
	blockedBy := fmt.Sprint(in.Before.Extra["scheduler_message"])
	if blockedBy == "<nil>" || blockedBy == "" {
		blockedBy = "claim " + in.ClaimName + " missing"
	}
	switch {
	case !found || !after.OK():
		eff.Effect, eff.Reason = types.EffectUnknown, "after unavailable: "+orUnknown(after.UnavailableReason)
	case why != "":
		eff.Effect, eff.Reason = types.EffectUnknown, "claim state unobservable at judgement: "+why
	case phase != string(corev1.ClaimBound):
		eff.Effect, eff.Reason = types.EffectUnknown, fmt.Sprintf("claim %s is %s (not Bound) at judgement; whether provisioning unblocked %s is not judged", in.ClaimName, orUnknown(phase), id)
	case *after.Value >= 1:
		g := 1.0
		eff.Gain = &g
		eff.Effect, eff.Verification = types.EffectImproved, types.VerificationVerified
		eff.Reason = fmt.Sprintf("claim %s Bound; workload pod %s scheduled on %v (phase %v) within %s (blocked since %s: %s)",
			in.ClaimName, id, after.Extra["node"], after.Extra["phase"], waited, since, truncateReason(blockedBy))
	default:
		g := 0.0
		eff.Gain, eff.Verification = &g, types.VerificationVerified
		eff.Effect = types.EffectNoEffect
		now := fmt.Sprint(after.Extra["scheduler_message"])
		if now == "<nil>" || now == "" {
			now = "no scheduler message (PodScheduled condition not set)"
		}
		eff.Reason = fmt.Sprintf("claim %s Bound but workload pod %s still Pending after %s for another reason: %s", in.ClaimName, id, waited, truncateReason(now))
	}
	return eff
}

func truncateReason(s string) string {
	if len(s) <= 200 {
		return s
	}
	return s[:200] + "..."
}
