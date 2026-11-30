package k8s

// v2.13 bundle 1: operator 롤백(caching/provisioning)이 claim 을 지우기 전에 "그 claim 을 쓰는 파드가 있는지" 확인한다.

import (
	"context"
	"fmt"
	"sort"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// PodsUsingClaim 은 namespace 안에서 claim 을 볼륨으로 참조하는 종료되지 않은 파드(ns/name, 이름순)다.
// Succeeded/Failed 파드는 제외한다(Kubernetes PVC 보호와 같은 기준). 읽지 못하면 error 다 — "사용 안 함"으로 보지 않는다.
func PodsUsingClaim(ctx context.Context, kube kubernetes.Interface, namespace, claim string) ([]string, error) {
	if kube == nil {
		return nil, fmt.Errorf("kubernetes client is not configured")
	}
	list, err := kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list pods in %s: %w", namespace, err)
	}
	var out []string
	for i := range list.Items {
		p := &list.Items[i]
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, v := range p.Spec.Volumes {
			if v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claim {
				out = append(out, p.Namespace+"/"+p.Name)
				break
			}
		}
	}
	sort.Strings(out)
	return out, nil
}

// PodsUsingClaim 은 controller.ClaimUsersReader 구현이다.
func (c CacheCopier) PodsUsingClaim(ctx context.Context, namespace, claim string) ([]string, error) {
	return PodsUsingClaim(ctx, c.Kube, namespace, claim)
}

// PodsUsingClaim 은 controller.ClaimUsersReader 구현이다.
func (c *Client) PodsUsingClaim(ctx context.Context, namespace, claim string) ([]string, error) {
	return PodsUsingClaim(ctx, c.clientset, namespace, claim)
}
