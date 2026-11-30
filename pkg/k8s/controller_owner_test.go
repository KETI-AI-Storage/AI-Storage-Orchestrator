package k8s

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A bare pod (no owner) has no controlling owner ref -> migratable under the current model.
func TestControllerOwnerRef_BarePodReturnsNil(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bare", Namespace: "ns"}}
	if ref := ControllerOwnerRef(pod); ref != nil {
		t.Fatalf("bare pod: want nil owner ref, got %+v", ref)
	}
}

// A Deployment-managed pod is owned (Controller=true) by a ReplicaSet. This is the case the
// migration model cannot handle: deleting it just makes the ReplicaSet recreate the original.
func TestControllerOwnerRef_ReplicaSetOwnedReturnsRef(t *testing.T) {
	ctrl := true
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "web-5c8d-abcde",
		Namespace: "ns",
		OwnerReferences: []metav1.OwnerReference{
			{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "web-5c8d", Controller: &ctrl},
		},
	}}
	ref := ControllerOwnerRef(pod)
	if ref == nil {
		t.Fatal("replicaset-owned pod: want owner ref, got nil")
	}
	if ref.Kind != "ReplicaSet" || ref.Name != "web-5c8d" {
		t.Fatalf("unexpected owner ref: %+v", ref)
	}
}

// A non-controlling owner reference (Controller=false) does not recreate the pod, so it must
// not be treated as controller-managed.
func TestControllerOwnerRef_NonControllerOwnerReturnsNil(t *testing.T) {
	notCtrl := false
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "p",
		Namespace: "ns",
		OwnerReferences: []metav1.OwnerReference{
			{APIVersion: "v1", Kind: "Something", Name: "x", Controller: &notCtrl},
		},
	}}
	if ref := ControllerOwnerRef(pod); ref != nil {
		t.Fatalf("non-controller owner: want nil, got %+v", ref)
	}
}

func TestIsMigratableController(t *testing.T) {
	ctrl := true
	jobRef := &metav1.OwnerReference{Kind: "Job", Name: "train", Controller: &ctrl}
	rsRef := &metav1.OwnerReference{Kind: "ReplicaSet", Name: "web-5c8d", Controller: &ctrl}

	if !IsMigratableController(jobRef) {
		t.Fatal("Job owner: want migratable=true")
	}
	if IsMigratableController(rsRef) {
		t.Fatal("ReplicaSet owner: want migratable=false")
	}
	if IsMigratableController(nil) {
		t.Fatal("nil owner: want migratable=false")
	}
}
