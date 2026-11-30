package operatorfacade

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// KubeControlNodes 는 보고서 효과 판정의 비교군 후보 노드다: Ready·스케줄 가능·전용 control-plane 아님(v2.13).
type KubeControlNodes struct{ Kube kubernetes.Interface }

// Names 는 비교군 후보 노드 이름이다. 소스·목적지 제외는 호출하는 쪽이 한다.
func (k KubeControlNodes) Names(ctx context.Context) ([]string, error) {
	if k.Kube == nil {
		return nil, nil
	}
	list, err := k.Kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []string
	for i := range list.Items {
		n := &list.Items[i]
		if n.Spec.Unschedulable || !nodeReady(n) || dedicatedControlPlane(n) {
			continue
		}
		out = append(out, n.Name)
	}
	return out, nil
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func dedicatedControlPlane(n *corev1.Node) bool {
	for _, t := range n.Spec.Taints {
		if (t.Key == "node-role.kubernetes.io/control-plane" || t.Key == "node-role.kubernetes.io/master") &&
			(t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute) {
			return true
		}
	}
	return false
}
