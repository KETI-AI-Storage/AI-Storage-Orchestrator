package controller

import (
	"context"
	"errors"
	"testing"

	apollov1 "ai-storage-orchestrator/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// metricsUnavailableK8sClient는 워크로드 메트릭 수집이 항상 실패하는 K8sClientInterface다.
type metricsUnavailableK8sClient struct {
	MockK8sClient
}

func (m *metricsUnavailableK8sClient) GetWorkloadPodMetrics(ctx context.Context, namespace, workloadName string) (int32, int32, int32, int64, int64, int64, error) {
	return 0, 0, 0, 0, 0, 0, errors.New("metrics-server unavailable")
}

// TestStorageHPAReconcileDoesNotSimulateMetricsWhenCollectionFails는 메트릭 수집이 실패하면
// 시간 기반 모의값으로 스케일링을 판단하지 않고 Failed 상태로 남기는지 검증한다(날조 금지).
func TestStorageHPAReconcileDoesNotSimulateMetricsWhenCollectionFails(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := apollov1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	replicas := int32(2)
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "ns"},
		Spec:       appsv1.DeploymentSpec{Replicas: &replicas},
	}
	hpa := &apollov1.StorageHPA{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer-hpa", Namespace: "ns"},
	}
	hpa.Spec.WorkloadRef.Kind = "Deployment"
	hpa.Spec.WorkloadRef.Name = "trainer"
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deployment, hpa).WithStatusSubresource(hpa).Build()
	reconciler := NewStorageHPAReconciler(kube, scheme, &metricsUnavailableK8sClient{})

	_, _ = reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ns", Name: "trainer-hpa"}})

	var got apollov1.StorageHPA
	if err := kube.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "trainer-hpa"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != apollov1.StorageHPAPhaseFailed {
		t.Fatalf("expected Failed phase when metrics unavailable, got %q (message=%q)", got.Status.Phase, got.Status.Message)
	}
	var dep appsv1.Deployment
	if err := kube.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: "trainer"}, &dep); err != nil {
		t.Fatal(err)
	}
	if *dep.Spec.Replicas != replicas {
		t.Fatalf("expected no scaling without real metrics, replicas changed %d -> %d", replicas, *dep.Spec.Replicas)
	}
}
