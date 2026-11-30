package controller

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	metricsfake "k8s.io/metrics/pkg/client/clientset/versioned/fake"

	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/types"
)

// A Deployment/ReplicaSet-managed pod must be rejected BEFORE any side effect: no optimized
// pod is created and no external storage hook fires. Otherwise deleting the original just lets
// the owning controller recreate it — duplicate pods, no request reduction.
func TestStartMigration_RejectsControllerManagedPod(t *testing.T) {
	ctrl := true
	owned := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "web-5c8d-abcde",
			Namespace: "ai-storage-workloads",
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-5c8d", Controller: &ctrl},
			},
		},
		Spec: corev1.PodSpec{NodeName: "tb-w1", Containers: []corev1.Container{{Name: "app", Image: "busybox"}}},
	}
	cs := k8sfake.NewSimpleClientset(owned)
	client := k8s.NewClientWithClientset(cs, metricsfake.NewSimpleClientset())
	gl := &recordingGluesys{}
	mc := NewMigrationController(client, gl, NewStageExecutionPlanStore())

	resp, err := mc.StartMigration(&types.MigrationRequest{
		PodName:      "web-5c8d-abcde",
		PodNamespace: "ai-storage-workloads",
		SourceNode:   "tb-w1",
		TargetNode:   "tb-w2",
	})
	if err != nil {
		t.Fatalf("StartMigration: unexpected error (want rejected response): %v", err)
	}
	if resp.Status != types.MigrationStatusRejected {
		t.Fatalf("status = %q, want %q", resp.Status, types.MigrationStatusRejected)
	}
	if !strings.Contains(resp.Message, "ControllerManagedPodUnsupported") {
		t.Fatalf("message %q missing machine reason ControllerManagedPodUnsupported", resp.Message)
	}
	if gl.prepareCalls != 0 || gl.placementCalls != 0 {
		t.Fatalf("external storage hook fired on rejected migration: prepare=%d placement=%d", gl.prepareCalls, gl.placementCalls)
	}
	pods, _ := cs.CoreV1().Pods("ai-storage-workloads").List(context.Background(), metav1.ListOptions{})
	if len(pods.Items) != 1 {
		t.Fatalf("pod count = %d, want 1 (no migrated pod created; original untouched)", len(pods.Items))
	}
}

// A bare pod has no controller, so the fail-closed guard must let it through unchanged.
func TestRejectIfControllerManaged_BarePodAllowed(t *testing.T) {
	bare := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "oe2e-target", Namespace: "ai-storage-workloads"},
		Spec:       corev1.PodSpec{NodeName: "tb-w1", Containers: []corev1.Container{{Name: "app", Image: "busybox"}}},
	}
	cs := k8sfake.NewSimpleClientset(bare)
	client := k8s.NewClientWithClientset(cs, metricsfake.NewSimpleClientset())
	mc := NewMigrationController(client, &recordingGluesys{}, NewStageExecutionPlanStore())

	resp, rejected, ownerRef := mc.rejectIfControllerManaged(&types.MigrationRequest{
		PodName:      "oe2e-target",
		PodNamespace: "ai-storage-workloads",
		TargetNode:   "tb-w2",
	})
	if rejected {
		t.Fatalf("bare pod was rejected: %+v", resp)
	}
	if ownerRef != nil {
		t.Fatalf("bare pod: want nil owner ref, got %+v", ownerRef)
	}
}

func TestRejectIfControllerManaged_JobPodAllowed(t *testing.T) {
	ctrl := true
	jobPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "train-abcde",
			Namespace: "ai-storage-workloads",
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "batch/v1", Kind: "Job", Name: "train", Controller: &ctrl},
			},
		},
		Spec: corev1.PodSpec{NodeName: "tb-w1", Containers: []corev1.Container{{Name: "training", Image: "busybox"}}},
	}
	cs := k8sfake.NewSimpleClientset(jobPod)
	client := k8s.NewClientWithClientset(cs, metricsfake.NewSimpleClientset())
	mc := NewMigrationController(client, &recordingGluesys{}, NewStageExecutionPlanStore())

	resp, rejected, ownerRef := mc.rejectIfControllerManaged(&types.MigrationRequest{
		PodName:      "train-abcde",
		PodNamespace: "ai-storage-workloads",
		TargetNode:   "tb-w2",
	})
	if rejected {
		t.Fatalf("Job-owned pod was rejected (should proceed to owner-aware migration): %+v", resp)
	}
	// The Job owner ref must be returned so the caller can cache it for owner-aware cleanup.
	if !k8s.IsMigratableController(ownerRef) || ownerRef.Name != "train" {
		t.Fatalf("Job-owned pod: want migratable owner ref for Job/train, got %+v", ownerRef)
	}
}

func TestDeleteOriginalPod_DeletesOwningJob(t *testing.T) {
	ctrl := true
	ns := "ai-storage-workloads"
	jobUID := k8stypes.UID("train-job-uid")
	owningJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "train", Namespace: ns, UID: jobUID}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "train-abcde", Namespace: ns,
		OwnerReferences: []metav1.OwnerReference{
			{APIVersion: "batch/v1", Kind: "Job", Name: "train", UID: jobUID, Controller: &ctrl},
		},
	}}
	cs := k8sfake.NewSimpleClientset(owningJob, pod)
	client := k8s.NewClientWithClientset(cs, metricsfake.NewSimpleClientset())
	mc := NewMigrationController(client, &recordingGluesys{}, NewStageExecutionPlanStore())

	migJob := &MigrationJob{
		ID:      "migration-test",
		ctx:     context.Background(),
		Request: &types.MigrationRequest{PodName: "train-abcde", PodNamespace: ns},
		OwnerRef: &metav1.OwnerReference{
			APIVersion: "batch/v1", Kind: "Job", Name: "train", UID: jobUID, Controller: &ctrl,
		},
		TargetRef: &MigrationTargetReference{Kind: "Job", Namespace: ns, Name: "train", UID: jobUID},
	}
	if err := mc.deleteOriginalPod(migJob); err != nil {
		t.Fatalf("deleteOriginalPod: %v", err)
	}
	if _, err := cs.BatchV1().Jobs(ns).Get(context.Background(), "train", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("owning Job should be deleted, got err=%v", err)
	}
}

// Cleanup must use the cached OwnerRef and never re-fetch the pod: the owning Job is deleted even
// when the original pod is already gone from the API (the transient-GetPod-failure analog). If
// deleteOriginalPod re-fetched, a non-NotFound blip would fall through to a plain pod delete and
// let the Job (backoffLimit) recreate the original — the regression this fix guards against.
func TestDeleteOriginalPod_UsesCachedOwnerRefWhenPodAbsent(t *testing.T) {
	ctrl := true
	ns := "ai-storage-workloads"
	jobUID := k8stypes.UID("cached-job-uid")
	owningJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "train", Namespace: ns, UID: jobUID}}
	// Note: the original pod is intentionally NOT in the clientset.
	cs := k8sfake.NewSimpleClientset(owningJob)
	client := k8s.NewClientWithClientset(cs, metricsfake.NewSimpleClientset())
	mc := NewMigrationController(client, &recordingGluesys{}, NewStageExecutionPlanStore())

	migJob := &MigrationJob{
		ID:      "migration-cached",
		ctx:     context.Background(),
		Request: &types.MigrationRequest{PodName: "train-abcde", PodNamespace: ns},
		OwnerRef: &metav1.OwnerReference{
			APIVersion: "batch/v1", Kind: "Job", Name: "train", UID: jobUID, Controller: &ctrl,
		},
		TargetRef: &MigrationTargetReference{Kind: "Job", Namespace: ns, Name: "train", UID: jobUID},
	}
	if err := mc.deleteOriginalPod(migJob); err != nil {
		t.Fatalf("deleteOriginalPod: %v", err)
	}
	if _, err := cs.BatchV1().Jobs(ns).Get(context.Background(), "train", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("owning Job should be deleted via cached owner ref, got err=%v", err)
	}
}

func TestDeleteOriginalPod_BarePodDeletesPod(t *testing.T) {
	ns := "ai-storage-workloads"
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bare", Namespace: ns, UID: k8stypes.UID("bare-pod-uid")}}
	cs := k8sfake.NewSimpleClientset(pod)
	client := k8s.NewClientWithClientset(cs, metricsfake.NewSimpleClientset())
	mc := NewMigrationController(client, &recordingGluesys{}, NewStageExecutionPlanStore())

	migJob := &MigrationJob{
		ID:        "m",
		ctx:       context.Background(),
		Request:   &types.MigrationRequest{PodName: "bare", PodNamespace: ns},
		TargetRef: &MigrationTargetReference{Kind: "Pod", Namespace: ns, Name: "bare", UID: pod.UID},
	}
	if err := mc.deleteOriginalPod(migJob); err != nil {
		t.Fatalf("deleteOriginalPod: %v", err)
	}
	if _, err := cs.CoreV1().Pods(ns).Get(context.Background(), "bare", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("bare pod should be deleted, got err=%v", err)
	}
}

func TestDeleteOriginalPod_DoesNotDeleteReplacementPod(t *testing.T) {
	ctx := context.Background()
	ns := "ai-storage-workloads"
	replacement := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bare", Namespace: ns, UID: k8stypes.UID("replacement-uid")}}
	cs := k8sfake.NewSimpleClientset(replacement)
	mc := NewMigrationController(k8s.NewClientWithClientset(cs, metricsfake.NewSimpleClientset()), &recordingGluesys{}, NewStageExecutionPlanStore())
	migJob := &MigrationJob{
		ID: "replacement-guard", ctx: ctx,
		Request:   &types.MigrationRequest{PodName: replacement.Name, PodNamespace: ns},
		TargetRef: &MigrationTargetReference{Kind: "Pod", Namespace: ns, Name: replacement.Name, UID: k8stypes.UID("original-uid")},
	}
	if err := mc.deleteOriginalPod(migJob); err == nil || !strings.Contains(err.Error(), "UID changed") {
		t.Fatalf("replacement UID must prevent deletion: %v", err)
	}
	if _, err := cs.CoreV1().Pods(ns).Get(ctx, replacement.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("replacement Pod was deleted: %v", err)
	}
}
