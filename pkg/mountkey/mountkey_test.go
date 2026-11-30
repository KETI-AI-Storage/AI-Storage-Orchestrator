package mountkey

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// policy-engine mountkey.go·패키지 mountprobe.py와 같은 벡터.
func TestKeyVectors(t *testing.T) {
	for _, c := range []struct{ kind, name, want string }{
		{"p", "cluster.local/nfs-subdir-external-provisioner", "p-cluster.local-nfs-subdir-external-provisioner"},
		{"path", "/lustre/agent/clstvol", "path-lustre-agent-clstvol"},
		{"path", "/", "path-root"},
		{"p", strings.Repeat("very-long-provisioner-name.example.com/", 3), "p-very-long-provisioner-name.example.com-ver-cb387b9a"},
	} {
		if got := Key(c.kind, c.name); got != c.want {
			t.Fatalf("Key(%q,%q)=%q want %q", c.kind, c.name, got, c.want)
		}
	}
}

// 마이그레이션 stage 파드가 FailedMount로 끝나면 목적지 노드의 해당 키를 fail로 내린다(같은 노드 재시도 방지).
func TestReportMountFailureMarksNodeFail(t *testing.T) {
	nfs := "cluster.local/nfs-subdir-external-provisioner"
	cs := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "devmaster", Labels: map[string]string{
			LabelPrefix + Key("p", nfs): "ok", LabelPrefix + Key("p", nfs) + ProbedSuffix: "1"}}},
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pvc-01c9"}, Spec: corev1.PersistentVolumeSpec{StorageClassName: "nfs-client"}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "nfs-client"}, Provisioner: nfs},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "e1", Namespace: "w"}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "stage-pod"},
			Reason: "FailedMount", Message: `MountVolume.SetUp failed for volume "pvc-01c9" : mount failed: exit status 32`},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "e2", Namespace: "w"}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "other"},
			Reason: "FailedMount", Message: `MountVolume.SetUp failed for volume "pvc-zzz"`},
	)
	now := time.Unix(1_800_000_000, 0)
	keys, err := ReportMountFailure(context.Background(), cs, "w", "stage-pod", "devmaster", "migration-1", now)
	if err != nil || len(keys) != 1 || keys[0] != Key("p", nfs) {
		t.Fatalf("keys=%v err=%v", keys, err)
	}
	n, _ := cs.CoreV1().Nodes().Get(context.Background(), "devmaster", metav1.GetOptions{})
	k := LabelPrefix + Key("p", nfs)
	if n.Labels[k] != "fail" || n.Labels[k+ProbedSuffix] != "1800000000" || !strings.Contains(n.Annotations[k+ReasonSuffix], "migration-1") ||
		!strings.Contains(n.Annotations[k+ReasonSuffix], "FailedMount") {
		t.Fatalf("node not marked: labels=%v ann=%v", n.Labels, n.Annotations)
	}
	// FailedMount가 아니면 아무것도 바꾸지 않는다
	keys, _ = ReportMountFailure(context.Background(), cs, "w", "no-events-pod", "devmaster", "migration-2", now)
	if len(keys) != 0 {
		t.Fatalf("no FailedMount → no change: %v", keys)
	}
}

// 클래스 없는 정적 NFS PV의 FailedMount도 정책 엔진·프로브와 같은 키(kubernetes.io/nfs)로 내린다(리뷰 #6).
func TestReportMountFailureStaticNFSPV(t *testing.T) {
	cs := fake.NewSimpleClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}},
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-static"}, Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Server: "s", Path: "/e"}}}},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "e", Namespace: "w"}, InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "p"}, Reason: "FailedMount", Message: `MountVolume.SetUp failed for volume "pv-static" : mount failed`},
	)
	keys, err := ReportMountFailure(context.Background(), cs, "w", "p", "n1", "m", time.Unix(1, 0))
	if err != nil || len(keys) != 1 || keys[0] != Key("p", InTreeNFSProvisioner) {
		t.Fatalf("keys=%v err=%v", keys, err)
	}
}
