package operatorfacade

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func returnFixture(cpuAlloc string, cordoned bool, pvZone string) *k8sfake.Clientset {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "src", Labels: map[string]string{"zone": "a"}},
		Spec: corev1.NodeSpec{Unschedulable: cordoned},
		Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpuAlloc), corev1.ResourceMemory: resource.MustParse("16Gi")},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	req := corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("1Gi")}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "w-migrated", Namespace: "ml"}, Spec: corev1.PodSpec{NodeName: "dst", Containers: []corev1.Container{{Name: "c", Resources: req}}}}
	busy := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "busy", Namespace: "x"}, Spec: corev1.PodSpec{NodeName: "src", Containers: []corev1.Container{{Name: "c", Resources: req}}}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "ml"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv1"}}
	pv := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv1"}}
	if pvZone != "" {
		pv.Spec.NodeAffinity = &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{pvZone}}}}}}}
	}
	return k8sfake.NewSimpleClientset(node, pod, busy, pvc, pv)
}

func TestKubeReturnChecker(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		kube     *k8sfake.Clientset
		ok       bool
		contains string
	}{
		{"fits", returnFixture("8", false, "a"), true, ""},
		{"no cpu", returnFixture("3", false, ""), false, "lacks cpu"},
		{"cordoned", returnFixture("8", true, ""), false, "cordoned"},
		{"pv affinity", returnFixture("8", false, "b"), false, "node affinity"},
	}
	for _, c := range cases {
		ok, reason := KubeReturnChecker{Kube: c.kube}.CanReturn(ctx, "ml", "w-migrated", "src", "data")
		if ok != c.ok || !strings.Contains(reason, c.contains) {
			t.Fatalf("%s: ok=%v reason=%q", c.name, ok, reason)
		}
	}
}
