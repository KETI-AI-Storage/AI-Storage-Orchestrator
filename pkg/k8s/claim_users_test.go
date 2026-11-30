package k8s

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func claimPod(name string, phase corev1.PodPhase, claims ...string) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ml"}, Status: corev1.PodStatus{Phase: phase}}
	for _, c := range claims {
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: c, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: c}}})
	}
	return p
}

func TestPodsUsingClaimCountsOnlyNonTerminatedPodsReferencingTheClaim(t *testing.T) {
	kube := fake.NewSimpleClientset(
		claimPod("train", corev1.PodRunning, "data", "w-cache"),
		claimPod("pending", corev1.PodPending, "w-cache"),
		claimPod("binder-done", corev1.PodSucceeded, "w-cache"),
		claimPod("failed", corev1.PodFailed, "w-cache"),
		claimPod("other", corev1.PodRunning, "data"),
	)
	got, err := PodsUsingClaim(context.Background(), kube, "ml", "w-cache")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "ml/pending,ml/train" {
		t.Fatalf("users = %v, want ml/pending,ml/train", got)
	}
	got, _ = CacheCopier{Kube: kube}.PodsUsingClaim(context.Background(), "ml", "nobody")
	if len(got) != 0 {
		t.Fatalf("unused claim users = %v", got)
	}
	if _, err := (CacheCopier{}).PodsUsingClaim(context.Background(), "ml", "w-cache"); err == nil {
		t.Fatal("no client must be an error (never 'unused')")
	}
}
