package operatorfacade

import (
	"context"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/controller"
	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const missingClaimMsg = `0/2 nodes are available: persistentvolumeclaim "w-input" not found. preemption: 0/2 nodes are available: 2 Preemption is not helpful for scheduling.`

func blockedPod(since time.Time) *corev1.Pod {
	p := pendingPod("ml", "w", since)
	p.Status.Conditions[0].Message = missingClaimMsg
	p.Spec.Volumes = []corev1.Volume{{Name: "in", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "w-input"}}}}
	return p
}

func boundClaim() *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "w-input"},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound}}
}

func newProvisioningEffect(cs *fake.Clientset, clk *preemptClock) ProvisioningEffect {
	return ProvisioningEffect{Reads: KubeProvisioningReads{Kube: cs}, Window: 2 * time.Minute, PollInterval: 10 * time.Second,
		Now: clk.Now, Sleep: clk.Sleep}
}

var _ controller.ProvisioningEffectJudge = ProvisioningEffect{}

func TestProvisioningBeforeIsTheBlockedPodState(t *testing.T) {
	cs := fake.NewSimpleClientset(blockedPod(pT0.Add(-3 * time.Minute)))
	clk := &preemptClock{now: pT0}
	before, trace := newProvisioningEffect(cs, clk).CaptureBlocked(context.Background(), "ml", "w", "w-input")
	if !before.OK() || *before.Value != 0 || trace != "tr-hi" {
		t.Fatalf("before %+v trace %q", before, trace)
	}
	if before.Extra["claim"] != "w-input" || !strings.Contains(before.Extra["scheduler_message"].(string), "not found") ||
		before.Extra["blocked_since"] != pT0.Add(-3*time.Minute).Format(time.RFC3339) {
		t.Fatalf("extra %+v", before.Extra)
	}
	gone, _ := newProvisioningEffect(fake.NewSimpleClientset(), clk).CaptureBlocked(context.Background(), "ml", "w", "w-input")
	if gone.OK() || !strings.Contains(gone.UnavailableReason, "no longer exists") {
		t.Fatalf("missing pod must be unmeasured: %+v", gone)
	}
}

func TestProvisioningImprovedWhenThePodIsScheduledAfterTheClaimIsBound(t *testing.T) {
	cs := fake.NewSimpleClientset(blockedPod(pT0.Add(-3*time.Minute)), boundClaim())
	clk := &preemptClock{now: pT0}
	clk.hook = func(now time.Time) {
		if now.Sub(pT0) >= 20*time.Second {
			p, _ := cs.CoreV1().Pods("ml").Get(context.Background(), "w", metav1.GetOptions{})
			p.Spec.NodeName, p.Status.Phase = "w1", corev1.PodRunning
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
			_, _ = cs.CoreV1().Pods("ml").Update(context.Background(), p, metav1.UpdateOptions{})
		}
	}
	pe := newProvisioningEffect(cs, clk)
	before, _ := pe.CaptureBlocked(context.Background(), "ml", "w", "w-input")
	eff := pe.JudgeProvisioning(context.Background(), controller.ProvisioningEffectInput{Namespace: "ml", PodName: "w", ClaimName: "w-input",
		Before: before, ActedAt: pT0})
	if eff.Effect != types.EffectImproved || eff.Verification != types.VerificationVerified || eff.Basis != ProvisioningEffectBasis ||
		*eff.After.Value != 1 || eff.After.Extra["node"] != "w1" || eff.After.Extra["phase"] != "Running" || eff.After.Extra["pvc_phase"] != "Bound" {
		t.Fatalf("effect %+v after %+v", eff, eff.After)
	}
	if !strings.Contains(eff.Reason, "w-input") || !strings.Contains(eff.Reason, "w1") {
		t.Fatalf("reason %q", eff.Reason)
	}
}

func TestProvisioningNoEffectWhenClaimBoundButPodStillPendingForAnotherReason(t *testing.T) {
	cs := fake.NewSimpleClientset(blockedPod(pT0.Add(-3*time.Minute)), boundClaim())
	clk := &preemptClock{now: pT0}
	pe := newProvisioningEffect(cs, clk)
	before, _ := pe.CaptureBlocked(context.Background(), "ml", "w", "w-input")
	p, _ := cs.CoreV1().Pods("ml").Get(context.Background(), "w", metav1.GetOptions{})
	p.Status.Conditions[0].Message = "0/2 nodes are available: 2 Insufficient cpu."
	_, _ = cs.CoreV1().Pods("ml").Update(context.Background(), p, metav1.UpdateOptions{})
	eff := pe.JudgeProvisioning(context.Background(), controller.ProvisioningEffectInput{Namespace: "ml", PodName: "w", ClaimName: "w-input",
		Before: before, ActedAt: pT0})
	if eff.Effect != types.EffectNoEffect || eff.Verification != types.VerificationVerified || *eff.After.Value != 0 {
		t.Fatalf("effect %+v", eff)
	}
	if !strings.Contains(eff.Reason, "Insufficient cpu") || !strings.Contains(eff.Reason, "Bound") {
		t.Fatalf("reason must state the other blocker: %q", eff.Reason)
	}
}

func TestProvisioningUnknownCases(t *testing.T) {
	clk := &preemptClock{now: pT0}
	// before unmeasured
	eff := newProvisioningEffect(fake.NewSimpleClientset(), clk).JudgeProvisioning(context.Background(),
		controller.ProvisioningEffectInput{Namespace: "ml", PodName: "w", ClaimName: "w-input", Before: types.OperatorEffectSample{UnavailableReason: "x"}, ActedAt: pT0})
	if eff.Effect != types.EffectUnknown || !strings.Contains(eff.Reason, "before unavailable") {
		t.Fatalf("before unavailable: %+v", eff)
	}
	// already scheduled before the claim was provisioned
	one := 1.0
	eff = newProvisioningEffect(fake.NewSimpleClientset(), clk).JudgeProvisioning(context.Background(),
		controller.ProvisioningEffectInput{Namespace: "ml", PodName: "w", ClaimName: "w-input", Before: types.OperatorEffectSample{Value: &one}, ActedAt: pT0})
	if eff.Effect != types.EffectUnknown || !strings.Contains(eff.Reason, "already scheduled") {
		t.Fatalf("already scheduled: %+v", eff)
	}
	// pod deleted during the window
	cs := fake.NewSimpleClientset(blockedPod(pT0.Add(-time.Minute)), boundClaim())
	pe := newProvisioningEffect(cs, clk)
	before, _ := pe.CaptureBlocked(context.Background(), "ml", "w", "w-input")
	_ = cs.CoreV1().Pods("ml").Delete(context.Background(), "w", metav1.DeleteOptions{})
	eff = pe.JudgeProvisioning(context.Background(), controller.ProvisioningEffectInput{Namespace: "ml", PodName: "w", ClaimName: "w-input", Before: before, ActedAt: pT0})
	if eff.Effect != types.EffectUnknown || !strings.Contains(eff.Reason, "no longer exists") {
		t.Fatalf("deleted pod: %+v", eff)
	}
	// claim not Bound at judgement and pod still Pending
	cs = fake.NewSimpleClientset(blockedPod(pT0.Add(-time.Minute)))
	pe = newProvisioningEffect(cs, &preemptClock{now: pT0})
	before, _ = pe.CaptureBlocked(context.Background(), "ml", "w", "w-input")
	eff = pe.JudgeProvisioning(context.Background(), controller.ProvisioningEffectInput{Namespace: "ml", PodName: "w", ClaimName: "w-input", Before: before, ActedAt: pT0})
	if eff.Effect != types.EffectUnknown || !strings.Contains(eff.Reason, "w-input") {
		t.Fatalf("claim unreadable: %+v", eff)
	}
}
