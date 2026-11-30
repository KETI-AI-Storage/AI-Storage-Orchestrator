package k8s

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestDisruptionBudgetForMatchesTheSelectingPDBOnly(t *testing.T) {
	web := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "ml", Labels: map[string]string{"app": "web"}}}
	batch := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "batch", Namespace: "ml", Labels: map[string]string{"app": "batch"}}}
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Name: "web-pdb", Namespace: "ml"},
		Spec:   policyv1.PodDisruptionBudgetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}},
		Status: policyv1.PodDisruptionBudgetStatus{DisruptionsAllowed: 1}}
	kube := fake.NewSimpleClientset(web, batch, pdb)
	name, allowed, found, err := DisruptionBudgetFor(context.Background(), kube, "ml", "web-1")
	if err != nil || !found || name != "web-pdb" || allowed != 1 {
		t.Fatalf("web: %q %d %v %v", name, allowed, found, err)
	}
	if _, _, found, err := DisruptionBudgetFor(context.Background(), kube, "ml", "batch"); err != nil || found {
		t.Fatalf("batch has no PDB: found=%v err=%v", found, err)
	}
}

func TestPodResourceInfoCarriesOwnerName(t *testing.T) {
	ctrl := true
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "train-0", Namespace: "ml", UID: "u",
		OwnerReferences: []metav1.OwnerReference{{Kind: "Job", Name: "train", UID: "j", Controller: &ctrl}}}}
	c := &Client{clientset: fake.NewSimpleClientset(p)}
	info, err := c.GetPodResourceInfo(context.Background(), "ml", "train-0")
	if err != nil {
		t.Fatal(err)
	}
	if info.OwnerKind != "Job" || info.OwnerName != "train" {
		t.Fatalf("owner %q/%q", info.OwnerKind, info.OwnerName)
	}
}
