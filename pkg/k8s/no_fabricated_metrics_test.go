package k8s

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
)

// TestGetNodeStorageMetricsReturnsErrorWhenExporterUnreachable는 node_exporter에 닿지 못하면
// 노드 이름 해시로 만든 모의값 대신 오류를 반환하는지 검증한다(날조 금지).
func TestGetNodeStorageMetricsReturnsErrorWhenExporterUnreachable(t *testing.T) {
	c := NewClientWithClientset(k8sfake.NewSimpleClientset(), nil)

	readMBps, writeMBps, iops, util, err := c.GetNodeStorageMetrics(context.Background(), "unreachable-node.invalid")

	if err == nil {
		t.Fatalf("expected error when node_exporter unreachable, got read=%d write=%d iops=%d util=%d", readMBps, writeMBps, iops, util)
	}
}

// TestCalculatePodStorageMetricsDoesNotEstimateFromPVCSize는 실측(Prometheus)이 없을 때
// PVC 크기 기반 추정값이나 난수를 만들지 않고 0(데이터 없음)을 반환하는지 검증한다.
func TestCalculatePodStorageMetricsDoesNotEstimateFromPVCSize(t *testing.T) {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "ns"},
		Spec: corev1.PersistentVolumeClaimSpec{
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Ti")},
			},
		},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "ns"},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{
			Name:         "data",
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}},
		}}},
	}
	c := NewClientWithClientset(k8sfake.NewSimpleClientset(pvc, pod), nil)

	readMBps, writeMBps, iops := c.calculatePodStorageMetrics(context.Background(), pod)

	if readMBps != 0 || writeMBps != 0 || iops != 0 {
		t.Fatalf("expected no fabricated storage metrics without real source, got read=%d write=%d iops=%d", readMBps, writeMBps, iops)
	}
}

// TestCalculatePodGPUUtilizationReportsUnavailableWithoutDCGM는 DCGM에 닿지 못하면
// 난수 모의값(60~89%) 대신 측정 불가(ok=false)를 반환하는지 검증한다.
func TestCalculatePodGPUUtilizationReportsUnavailableWithoutDCGM(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-trainer", Namespace: "ns"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "train",
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			},
		}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	c := NewClientWithClientset(k8sfake.NewSimpleClientset(pod), nil)

	util, ok := c.calculatePodGPUUtilization(pod)

	if ok {
		t.Fatalf("expected GPU utilization unavailable without DCGM, got util=%d ok=true", util)
	}
}
