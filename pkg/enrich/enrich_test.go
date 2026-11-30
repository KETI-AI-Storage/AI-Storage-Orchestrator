// Package enrich의 테스트는 스냅샷 보강값과 근거 표기를 검증한다.
//
// Author: 미정 <미정>
// Created: 2026-10-12
package enrich

import (
	"context"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

const ns = "kubeflow-user-example-com"

func f(v float64) *float64 { return &v }

func pvcPod(name, uid, node, claim, ownerKind, ownerName, ownerUID string, phase corev1.PodPhase) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, UID: k8stypes.UID(uid)},
		Spec:   corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{Phase: phase}}
	if claim != "" {
		p.Spec.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}}}
	}
	if ownerKind != "" {
		p.OwnerReferences = []metav1.OwnerReference{{Kind: ownerKind, Name: ownerName, UID: k8stypes.UID(ownerUID)}}
	}
	return p
}

func baseSnap() *types.StorageSnapshotV1 {
	return &types.StorageSnapshotV1{SnapshotID: "s-train", TraceID: "tr-1", Pod: ns + "/train-0", Node: "n1", CollectedAt: time.Unix(2000, 0).UTC(),
		Connection: &types.SnapshotConnection{Namespace: ns, PodUID: "pod-self", StageID: "train", WorkflowUID: "wf-1",
			Volumes: []types.VolumeRef{{PVC: "pvc-a", MountPath: "/a"}, {PVC: "pvc-missing", MountPath: "/m"}}},
		Volumes: []types.VolumeMetrics{
			{PVC: "pvc-a", MountPath: "/a", Metrics: map[string]types.MetricSample{"app_read_bytes": {Value: f(800), Availability: "available", Quality: "measured", Source: "bpf"}}},
			{PVC: "pvc-missing", MountPath: "/m", Metrics: map[string]types.MetricSample{"app_read_bytes": {Value: f(500), Availability: "available", Quality: "measured", Source: "bpf"}}},
		}}
}

func objects() []runtime.Object {
	return []runtime.Object{
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "pvc-a", Namespace: ns, UID: "pvc-a-uid"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv-a"}},
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-a", UID: "pv-a-uid"}},
		pvcPod("train-0", "pod-self", "n1", "pvc-a", "Job", "train-job", "job-uid", corev1.PodRunning),
		pvcPod("other-0", "o0", "n1", "pvc-a", "Job", "other-job", "oj", corev1.PodRunning),
		pvcPod("other-1", "o1", "n1", "pvc-a", "Job", "other-job", "oj", corev1.PodRunning),
		pvcPod("noio", "o2", "n1", "", "", "", "", corev1.PodRunning),
		pvcPod("elsewhere", "o3", "n2", "pvc-b", "Job", "far", "fj", corev1.PodRunning),
		pvcPod("done", "o4", "n1", "pvc-a", "Job", "old", "oldj", corev1.PodSucceeded),
	}
}

func workload(jobUID string, created time.Time, admittedAfter time.Duration) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kueue.x-k8s.io/v1beta1", "kind": "Workload",
		"metadata": map[string]interface{}{"name": "job-train-job-abc", "namespace": ns, "creationTimestamp": created.UTC().Format(time.RFC3339),
			"ownerReferences": []interface{}{map[string]interface{}{"apiVersion": "batch/v1", "kind": "Job", "name": "train-job", "uid": jobUID}}},
		"status": map[string]interface{}{"conditions": []interface{}{
			map[string]interface{}{"type": "QuotaReserved", "status": "True", "lastTransitionTime": created.Add(admittedAfter).UTC().Format(time.RFC3339)}}},
	}}
	return u
}

func newEnricher(t *testing.T, history []*types.StorageSnapshotV1, dynObjs ...runtime.Object) *Enricher {
	t.Helper()
	scheme := runtime.NewScheme()
	gvrs := map[schema.GroupVersionResource]string{workloadGVR: "WorkloadList"}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrs, dynObjs...)
	return &Enricher{Client: fake.NewSimpleClientset(objects()...), Dynamic: dyn,
		History: func(context.Context, string) ([]*types.StorageSnapshotV1, error) { return history, nil }}
}

// TestEnrichVolumesIdentity는 PVC와 PV 식별자 보강 결과를 검증한다.
func TestEnrichVolumesIdentity(t *testing.T) {
	s := baseSnap()
	newEnricher(t, nil).Enrich(context.Background(), s)
	v := s.Connection.Volumes
	if v[0].PVCUID != "pvc-a-uid" || v[0].VolumeID == nil || v[0].VolumeID.Value != "pv-a-uid" || v[0].VolumeID.Availability != "partial" || v[0].VolumeID.Reason == "" {
		t.Fatalf("vol0 = %+v %+v", v[0], v[0].VolumeID)
	}
	if v[1].VolumeID == nil || v[1].VolumeID.Availability != "unavailable" || v[1].VolumeID.Reason == "" {
		t.Fatalf("missing pvc = %+v", v[1].VolumeID)
	}
}

// TestEnrichConcurrentJobs는 동일 노드의 동시 작업 수를 검증한다.
func TestEnrichConcurrentJobs(t *testing.T) {
	s := baseSnap()
	newEnricher(t, nil).Enrich(context.Background(), s)
	c := s.Metrics.ConcurrentJobCount
	// 같은 노드에서 PVC를 마운트한 Running 워크로드(자기 Job 제외): other-job 1개
	if c == nil || c.Value == nil || *c.Value != 1 || c.Scope != "node" {
		t.Fatalf("concurrent = %+v", c)
	}
	vc := s.Volumes[0].Metrics["concurrent_job_count"]
	if vc.Value == nil || *vc.Value != 1 || vc.Scope != "volume" {
		t.Fatalf("volume concurrent = %+v", vc)
	}
}

// TestEnrichKueueWait는 Kueue 대기 시간 보강 결과를 검증한다.
func TestEnrichKueueWait(t *testing.T) {
	s := baseSnap()
	created := time.Unix(1000, 0)
	newEnricher(t, nil, workload("job-uid", created, 42*time.Second)).Enrich(context.Background(), s)
	k := s.Metrics.KueueWaitSeconds
	if k == nil || k.Value == nil || *k.Value != 42 {
		t.Fatalf("kueue = %+v", k)
	}
	s2 := baseSnap()
	s2.Pod = ns + "/noio"
	s2.Connection.PodUID = "o2"
	newEnricher(t, nil).Enrich(context.Background(), s2)
	if s2.Metrics.KueueWaitSeconds == nil || s2.Metrics.KueueWaitSeconds.Availability != "unavailable" || s2.Metrics.KueueWaitSeconds.Reason == "" {
		t.Fatalf("non-job kueue = %+v", s2.Metrics.KueueWaitSeconds)
	}
}

// TestEnrichStageTransfer는 단계 전환 읽기량이 proxy로 표시되는지 검증한다.
func TestEnrichStageTransfer(t *testing.T) {
	prev := &types.StorageSnapshotV1{SnapshotID: "s-prep", TraceID: "tr-1", Node: "n1", CollectedAt: time.Unix(1500, 0).UTC(),
		Connection: &types.SnapshotConnection{StageID: "preprocess", WorkflowUID: "wf-1"},
		Volumes:    []types.VolumeMetrics{{PVC: "pvc-a", Metrics: map[string]types.MetricSample{"app_write_bytes": {Value: f(1000), Availability: "available", Quality: "measured", Source: "bpf"}}}}}
	s := baseSnap()
	newEnricher(t, []*types.StorageSnapshotV1{prev, s}).Enrich(context.Background(), s)
	st := s.Metrics.StageTransferBytes
	if st == nil || st.Value == nil || *st.Value != 800 || st.Scope != "workflow" || st.Availability != "partial" || st.Quality != "proxy" || st.Reason == "" {
		t.Fatalf("stage transfer = %+v", st)
	}
	first := baseSnap()
	newEnricher(t, []*types.StorageSnapshotV1{first}).Enrich(context.Background(), first)
	if first.Metrics.StageTransferBytes.Availability != "unavailable" || first.Metrics.StageTransferBytes.Reason == "" {
		t.Fatalf("first stage = %+v", first.Metrics.StageTransferBytes)
	}
}
