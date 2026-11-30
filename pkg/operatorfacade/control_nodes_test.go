package operatorfacade

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

func TestKubeControlNodesReadySchedulableWorkersOnly(t *testing.T) {
	node := func(name string, ready bool, cordon bool, cp bool) *corev1.Node {
		st := corev1.ConditionFalse
		if ready {
			st = corev1.ConditionTrue
		}
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.NodeSpec{Unschedulable: cordon},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}}}
		if cp {
			n.Spec.Taints = []corev1.Taint{{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule}}
		}
		return n
	}
	cs := k8sfake.NewSimpleClientset(node("w1", true, false, false), node("w2", false, false, false), node("w3", true, true, false), node("cp", true, false, true))
	got, err := KubeControlNodes{Kube: cs}.Names(context.Background())
	if err != nil || !reflect.DeepEqual(got, []string{"w1"}) {
		t.Fatalf("%v %v", got, err)
	}
}
