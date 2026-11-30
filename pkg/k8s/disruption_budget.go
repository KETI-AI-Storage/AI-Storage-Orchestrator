package k8s

// v2.13 bundle 1: 선점 "서비스형은 최소 가용 복제본 범위 내" — 파드를 고르는 PodDisruptionBudget 의 허용 중단 수.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"
)

// DisruptionBudgetFor 는 파드를 고르는 PDB(여럿이면 이름을 ","로 잇고 허용 수는 가장 작은 값)와 status.disruptionsAllowed 다.
// 고르는 PDB 가 없으면 found=false — 최소 복제본 수를 지어내지 않는다.
func DisruptionBudgetFor(ctx context.Context, kube kubernetes.Interface, namespace, pod string) (string, int32, bool, error) {
	if kube == nil {
		return "", 0, false, fmt.Errorf("kubernetes client is not configured")
	}
	p, err := kube.CoreV1().Pods(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return "", 0, false, fmt.Errorf("get pod %s/%s: %w", namespace, pod, err)
	}
	list, err := kube.PolicyV1().PodDisruptionBudgets(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", 0, false, fmt.Errorf("list PodDisruptionBudgets in %s: %w", namespace, err)
	}
	var names []string
	var allowed int32
	for i := range list.Items {
		b := &list.Items[i]
		if b.Spec.Selector == nil {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(b.Spec.Selector)
		if err != nil || !sel.Matches(labels.Set(p.Labels)) {
			continue
		}
		if len(names) == 0 || b.Status.DisruptionsAllowed < allowed {
			allowed = b.Status.DisruptionsAllowed
		}
		names = append(names, b.Name)
	}
	if len(names) == 0 {
		return "", 0, false, nil
	}
	sort.Strings(names)
	return strings.Join(names, ","), allowed, true, nil
}

// DisruptionBudgetFor 는 controller.DisruptionBudgetReader 구현이다.
func (c *Client) DisruptionBudgetFor(ctx context.Context, namespace, pod string) (string, int32, bool, error) {
	return DisruptionBudgetFor(ctx, c.clientset, namespace, pod)
}
