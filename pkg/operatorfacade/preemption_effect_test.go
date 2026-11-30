package operatorfacade

import (
	"context"
	"strings"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

var pT0 = time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)

func pendingPod(ns, name string, since time.Time) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: k8stypes.UID("uid-" + name),
		Annotations: map[string]string{TraceIDAnnotation: "tr-hi"}},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled,
			Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "0/1 nodes are available: 1 Insufficient cpu.",
			LastTransitionTime: metav1.NewTime(since)}}}}
}

func nodePod(ns, name, node, cpu string, owner *metav1.OwnerReference) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: k8stypes.UID("uid-" + name)},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c",
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	if owner != nil {
		p.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	return p
}

func rsOwner(uid string) *metav1.OwnerReference {
	t := true
	return &metav1.OwnerReference{Kind: "ReplicaSet", Name: "rs", UID: k8stypes.UID(uid), Controller: &t}
}

// preemptClock 는 Sleep 으로 시간을 앞당기고, 매 poll 마다 hook 을 부른다(상태 변화 주입).
type preemptClock struct {
	now  time.Time
	hook func(time.Time)
}

func (c *preemptClock) Now() time.Time { return c.now }
func (c *preemptClock) Sleep(_ context.Context, d time.Duration) {
	c.now = c.now.Add(d)
	if c.hook != nil {
		c.hook(c.now)
	}
}

func newPreemptionEffect(cs *fake.Clientset, clk *preemptClock) PreemptionEffect {
	return PreemptionEffect{Pods: KubePreemptionPods{Kube: cs}, Window: 2 * time.Minute, PollInterval: 10 * time.Second,
		Now: clk.Now, Sleep: clk.Sleep}
}

func evicted(ns, name, cpu, ownerUID string) types.PreemptedPodInfo {
	return types.PreemptedPodInfo{PodName: name, PodNamespace: ns, Status: "success", UID: "uid-" + name, OwnerUID: ownerUID,
		RequestsReleased: types.ResourceAmount{CPU: cpu}}
}

func TestPreemptionBeforeIsMeasuredFromPodStatus(t *testing.T) {
	cs := fake.NewSimpleClientset(pendingPod("ml", "hi", pT0.Add(-3*time.Minute)))
	clk := &preemptClock{now: pT0}
	before, trace := newPreemptionEffect(cs, clk).CaptureBeneficiary(context.Background(), "ml", "hi")
	if !before.OK() || *before.Value != 0 || trace != "tr-hi" {
		t.Fatalf("before %+v trace %q", before, trace)
	}
	if before.Extra["unschedulable_since"] == nil || !strings.Contains(before.Extra["scheduler_message"].(string), "Insufficient cpu") {
		t.Fatalf("before extra %+v", before.Extra)
	}
	missing, _ := newPreemptionEffect(cs, clk).CaptureBeneficiary(context.Background(), "ml", "nope")
	if missing.OK() || missing.UnavailableReason == "" {
		t.Fatalf("missing beneficiary must be unavailable with a reason: %+v", missing)
	}
}

func TestPreemptionImprovedWhenBeneficiaryScheduledAndFreedMeasured(t *testing.T) {
	ben := pendingPod("ml", "hi", pT0.Add(-3*time.Minute))
	keep := nodePod("ml", "low-b", "w1", "500m", nil)
	cs := fake.NewSimpleClientset(ben, keep) // low-a (evicted) is already gone from the node
	clk := &preemptClock{now: pT0}
	pe := newPreemptionEffect(cs, clk)
	before, _ := pe.CaptureBeneficiary(context.Background(), "ml", "hi")
	clk.hook = func(now time.Time) {
		if now.Sub(pT0) >= 30*time.Second {
			p, _ := cs.CoreV1().Pods("ml").Get(context.Background(), "hi", metav1.GetOptions{})
			if p.Spec.NodeName == "" {
				p.Spec.NodeName = "w1"
				p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
				_, _ = cs.CoreV1().Pods("ml").Update(context.Background(), p, metav1.UpdateOptions{})
			}
		}
	}
	eff, freed := pe.JudgePreemption(context.Background(), PreemptionEffectInput{BeneficiaryNamespace: "ml", BeneficiaryName: "hi",
		NodeName: "w1", Evicted: []types.PreemptedPodInfo{evicted("ml", "low-a", "2", "")}, Before: before, ActedAt: pT0})
	if eff.Effect != types.EffectImproved || eff.Verification != types.VerificationVerified || *eff.After.Value != 1 {
		t.Fatalf("effect %+v", eff)
	}
	if eff.Basis != PreemptionEffectBasis || !strings.Contains(eff.Reason, "scheduled on w1") {
		t.Fatalf("basis/reason %q %q", eff.Basis, eff.Reason)
	}
	if freed.Availability != "available" || freed.CPUMilli != 2000 || len(freed.Gone) != 1 || freed.Gone[0] != "ml/low-a" {
		t.Fatalf("freed %+v", freed)
	}
	if clk.now.Sub(pT0) > time.Minute {
		t.Fatalf("judgement must stop once the beneficiary is scheduled (waited %s)", clk.now.Sub(pT0))
	}
}

func TestPreemptionDegradedWhenStillPendingAndEvictedDidNotComeBack(t *testing.T) {
	cs := fake.NewSimpleClientset(pendingPod("ml", "hi", pT0.Add(-3*time.Minute)))
	clk := &preemptClock{now: pT0}
	pe := newPreemptionEffect(cs, clk)
	before, _ := pe.CaptureBeneficiary(context.Background(), "ml", "hi")
	eff, freed := pe.JudgePreemption(context.Background(), PreemptionEffectInput{BeneficiaryNamespace: "ml", BeneficiaryName: "hi",
		NodeName: "w1", Evicted: []types.PreemptedPodInfo{evicted("ml", "low-a", "2", "")}, Before: before, ActedAt: pT0})
	if eff.Effect != types.EffectDegraded || *eff.After.Value != 0 || !strings.Contains(eff.Reason, "none came back") {
		t.Fatalf("effect %+v", eff)
	}
	if freed.CPUMilli != 2000 {
		t.Fatalf("freed %+v", freed)
	}
	if clk.now.Sub(pT0) < 2*time.Minute {
		t.Fatalf("still-pending must wait the whole window (waited %s)", clk.now.Sub(pT0))
	}
}

func TestPreemptionNoEffectWhenEvictedWorkloadCameBack(t *testing.T) {
	repl := nodePod("ml", "low-a-new", "w1", "2", rsOwner("rs-1"))
	cs := fake.NewSimpleClientset(pendingPod("ml", "hi", pT0.Add(-3*time.Minute)), repl)
	clk := &preemptClock{now: pT0}
	pe := newPreemptionEffect(cs, clk)
	before, _ := pe.CaptureBeneficiary(context.Background(), "ml", "hi")
	eff, freed := pe.JudgePreemption(context.Background(), PreemptionEffectInput{BeneficiaryNamespace: "ml", BeneficiaryName: "hi",
		NodeName: "w1", Evicted: []types.PreemptedPodInfo{evicted("ml", "low-a", "2", "rs-1")}, Before: before, ActedAt: pT0})
	if eff.Effect != types.EffectNoEffect || !strings.Contains(eff.Reason, "1/1 evicted") {
		t.Fatalf("effect %+v", eff)
	}
	// the evicted UID is gone from the node (the replacement is a different pod)
	if freed.CPUMilli != 2000 {
		t.Fatalf("freed %+v", freed)
	}
}

func TestPreemptionUnknownWhenBeneficiaryDeletedOrNoBeneficiary(t *testing.T) {
	cs := fake.NewSimpleClientset(pendingPod("ml", "hi", pT0.Add(-3*time.Minute)))
	clk := &preemptClock{now: pT0}
	pe := newPreemptionEffect(cs, clk)
	before, _ := pe.CaptureBeneficiary(context.Background(), "ml", "hi")
	_ = cs.CoreV1().Pods("ml").Delete(context.Background(), "hi", metav1.DeleteOptions{})
	eff, _ := pe.JudgePreemption(context.Background(), PreemptionEffectInput{BeneficiaryNamespace: "ml", BeneficiaryName: "hi",
		NodeName: "w1", Evicted: []types.PreemptedPodInfo{evicted("ml", "low-a", "2", "")}, Before: before, ActedAt: pT0})
	if eff.Effect != types.EffectUnknown || !strings.Contains(eff.Reason, "no longer exists") {
		t.Fatalf("deleted beneficiary: %+v", eff)
	}
	eff, freed := pe.JudgePreemption(context.Background(), PreemptionEffectInput{NodeName: "w1",
		Evicted: []types.PreemptedPodInfo{evicted("ml", "low-a", "2", "")}, ActedAt: pT0})
	if eff.Effect != types.EffectUnknown || !strings.Contains(eff.Reason, "no beneficiary") || freed.Availability != "available" {
		t.Fatalf("no beneficiary: %+v freed %+v", eff, freed)
	}
}

func TestPreemptionFreedCountsOnlyPodsGoneFromTheNode(t *testing.T) {
	still := nodePod("ml", "low-b", "w1", "1", nil)
	cs := fake.NewSimpleClientset(still)
	clk := &preemptClock{now: pT0}
	freed := newPreemptionEffect(cs, clk).measureFreed(context.Background(), "w1",
		[]types.PreemptedPodInfo{evicted("ml", "low-a", "2", ""), evicted("ml", "low-b", "1", "")})
	if freed.CPUMilli != 2000 || strings.Join(freed.StillAllocated, ",") != "ml/low-b" {
		t.Fatalf("freed %+v", freed)
	}
	done := nodePod("ml", "low-b", "w1", "1", nil)
	done.Status.Phase = corev1.PodFailed
	cs2 := fake.NewSimpleClientset(done)
	freed = newPreemptionEffect(cs2, clk).measureFreed(context.Background(), "w1", []types.PreemptedPodInfo{evicted("ml", "low-b", "1", "")})
	if freed.CPUMilli != 1000 {
		t.Fatalf("a terminal-phase pod no longer holds requests: %+v", freed)
	}
	none := PreemptionEffect{}.measureFreed(context.Background(), "w1", nil)
	if none.Availability != "unavailable" || none.Reason == "" {
		t.Fatalf("unconfigured reader must be unavailable: %+v", none)
	}
}
