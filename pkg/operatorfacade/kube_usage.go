// Package operatorfacade — v2.12 효과 판정·롤백의 Kubernetes 실측 입력.
package operatorfacade

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	metricsclientset "k8s.io/metrics/pkg/client/clientset/versioned"
)

// KubeUsageReader 는 metrics.k8s.io 에서 노드·파드 사용량을 읽는다.
type KubeUsageReader struct {
	Kube    kubernetes.Interface
	Metrics metricsclientset.Interface
}

// NodeUsage 는 노드 사용량을 할당 가능량 대비 %로 돌려준다.
func (r KubeUsageReader) NodeUsage(ctx context.Context, node string) (NodeUsage, error) {
	if r.Kube == nil || r.Metrics == nil {
		return NodeUsage{}, fmt.Errorf("metrics client is not configured")
	}
	m, err := r.Metrics.MetricsV1beta1().NodeMetricses().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return NodeUsage{}, err
	}
	n, err := r.Kube.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return NodeUsage{}, err
	}
	cpuCap, memCap := n.Status.Allocatable.Cpu().MilliValue(), n.Status.Allocatable.Memory().Value()
	if cpuCap <= 0 || memCap <= 0 {
		return NodeUsage{}, fmt.Errorf("node %s allocatable is zero", node)
	}
	return NodeUsage{
		CPUPercent:    float64(m.Usage.Cpu().MilliValue()) / float64(cpuCap) * 100,
		MemoryPercent: float64(m.Usage.Memory().Value()) / float64(memCap) * 100,
		Timestamp:     m.Timestamp.Time, Window: m.Window.Duration,
	}, nil
}

// PodUsage 는 파드 컨테이너 CPU 사용량 합(milli)이다.
func (r KubeUsageReader) PodUsage(ctx context.Context, namespace, pod string) (PodUsage, error) {
	if r.Metrics == nil {
		return PodUsage{}, fmt.Errorf("metrics client is not configured")
	}
	m, err := r.Metrics.MetricsV1beta1().PodMetricses(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return PodUsage{}, err
	}
	var total int64
	for _, c := range m.Containers {
		total += c.Usage.Cpu().MilliValue()
	}
	return PodUsage{CPUMilli: float64(total), Timestamp: m.Timestamp.Time, Window: m.Window.Duration}, nil
}

// KubeReturnChecker 는 소스 노드로 되돌아갈 수 있는지(노드 상태·taint·용량·PVC 마운트) 확인한다.
type KubeReturnChecker struct {
	Kube kubernetes.Interface
}

func podRequests(pod *corev1.Pod) (cpu, mem int64) {
	for _, c := range pod.Spec.Containers {
		cpu += c.Resources.Requests.Cpu().MilliValue()
		mem += c.Resources.Requests.Memory().Value()
	}
	return
}

func tolerates(pod *corev1.Pod, taint corev1.Taint) bool {
	for _, t := range pod.Spec.Tolerations {
		if t.ToleratesTaint(&taint) {
			return true
		}
	}
	return false
}

// CanReturn 은 pod 를 node 로 되돌릴 수 있으면 true, 아니면 구체적 사유를 돌려준다.
func (c KubeReturnChecker) CanReturn(ctx context.Context, namespace, podName, nodeName, pvcName string) (bool, string) {
	if c.Kube == nil {
		return false, "kubernetes client is not configured"
	}
	pod, err := c.Kube.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Sprintf("migrated pod %s/%s: %v", namespace, podName, err)
	}
	node, err := c.Kube.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Sprintf("source node %s: %v", nodeName, err)
	}
	if node.Spec.Unschedulable {
		return false, fmt.Sprintf("source node %s is cordoned", nodeName)
	}
	ready := false
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
			ready = true
		}
	}
	if !ready {
		return false, fmt.Sprintf("source node %s is not Ready", nodeName)
	}
	for _, taint := range node.Spec.Taints {
		if (taint.Effect == corev1.TaintEffectNoSchedule || taint.Effect == corev1.TaintEffectNoExecute) && !tolerates(pod, taint) {
			return false, fmt.Sprintf("source node %s has taint %s:%s not tolerated by the pod", nodeName, taint.Key, taint.Effect)
		}
	}
	// 용량: 할당 가능량 - (노드의 끝나지 않은 파드 요청 합) >= 이 파드 요청
	pods, err := c.Kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + nodeName})
	if err != nil {
		return false, fmt.Sprintf("list pods on %s: %v", nodeName, err)
	}
	var usedCPU, usedMem int64
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		pc, pm := podRequests(p)
		usedCPU += pc
		usedMem += pm
	}
	needCPU, needMem := podRequests(pod)
	freeCPU := node.Status.Allocatable.Cpu().MilliValue() - usedCPU
	freeMem := node.Status.Allocatable.Memory().Value() - usedMem
	if needCPU > freeCPU {
		return false, fmt.Sprintf("source node %s lacks cpu: needs %dm, free %dm (requests)", nodeName, needCPU, freeCPU)
	}
	if needMem > freeMem {
		return false, fmt.Sprintf("source node %s lacks memory: needs %s, free %s (requests)", nodeName,
			resource.NewQuantity(needMem, resource.BinarySI).String(), resource.NewQuantity(freeMem, resource.BinarySI).String())
	}
	// 마운트: PV 노드 어피니티와 CSI 드라이버 등록
	if strings.TrimSpace(pvcName) == "" {
		return true, ""
	}
	pvc, err := c.Kube.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, pvcName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Sprintf("pvc %s/%s: %v", namespace, pvcName, err)
	}
	if pvc.Spec.VolumeName == "" {
		return false, fmt.Sprintf("pvc %s/%s is not bound", namespace, pvcName)
	}
	pv, err := c.Kube.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Sprintf("pv %s: %v", pvc.Spec.VolumeName, err)
	}
	if pv.Spec.NodeAffinity != nil && pv.Spec.NodeAffinity.Required != nil && !nodeMatchesSelector(node, pv.Spec.NodeAffinity.Required) {
		return false, fmt.Sprintf("pv %s node affinity excludes %s", pv.Name, nodeName)
	}
	if pv.Spec.CSI != nil {
		csiNode, err := c.Kube.StorageV1().CSINodes().Get(ctx, nodeName, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Sprintf("csinode %s: %v", nodeName, err)
		}
		found := false
		for _, d := range csiNode.Spec.Drivers {
			if d.Name == pv.Spec.CSI.Driver {
				found = true
			}
		}
		if !found {
			return false, fmt.Sprintf("csi driver %s is not registered on %s", pv.Spec.CSI.Driver, nodeName)
		}
	}
	return true, ""
}

// nodeMatchesSelector 는 PV required node selector(OR of terms, AND of expressions)를 평가한다.
func nodeMatchesSelector(node *corev1.Node, sel *corev1.NodeSelector) bool {
	for _, term := range sel.NodeSelectorTerms {
		ok := true
		for _, e := range term.MatchExpressions {
			v, has := node.Labels[e.Key]
			switch e.Operator {
			case corev1.NodeSelectorOpIn:
				ok = ok && has && contains(e.Values, v)
			case corev1.NodeSelectorOpNotIn:
				ok = ok && !(has && contains(e.Values, v))
			case corev1.NodeSelectorOpExists:
				ok = ok && has
			case corev1.NodeSelectorOpDoesNotExist:
				ok = ok && !has
			default:
				ok = false
			}
		}
		for _, f := range term.MatchFields {
			if f.Key == "metadata.name" {
				switch f.Operator {
				case corev1.NodeSelectorOpIn:
					ok = ok && contains(f.Values, node.Name)
				case corev1.NodeSelectorOpNotIn:
					ok = ok && !contains(f.Values, node.Name)
				default:
					ok = false
				}
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func contains(values []string, v string) bool {
	for _, x := range values {
		if x == v {
			return true
		}
	}
	return false
}
