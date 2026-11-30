package mountkey

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const nfsProvisioner = "cluster.local/nfs-subdir-external-provisioner"

func hubFixture() *fake.Clientset {
	return fake.NewSimpleClientset(
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-1"}, Spec: corev1.PersistentVolumeSpec{StorageClassName: "storage-nvme"}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "storage-nvme"}, Provisioner: nfsProvisioner},
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "w", Name: "data"},
			Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv-1"}},
	)
}

// FailedMount 이벤트 → 허브에 보낼 실패 관측(키·사유). 다른 파드의 이벤트는 섞지 않는다.
func TestFailedMountKeys(t *testing.T) {
	cs := hubFixture()
	_, _ = cs.CoreV1().Events("w").Create(context.Background(), &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "e1", Namespace: "w"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "stage"},
		Reason:         "FailedMount", Message: `MountVolume.SetUp failed for volume "pv-1" : mount failed: exit status 32`,
	}, metav1.CreateOptions{})
	_, _ = cs.CoreV1().Events("w").Create(context.Background(), &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "e2", Namespace: "w"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "other"},
		Reason:         "FailedMount", Message: `MountVolume.SetUp failed for volume "pv-1"`,
	}, metav1.CreateOptions{})

	obs, err := FailedMountKeys(context.Background(), cs, "w", "stage")
	if err != nil {
		t.Fatalf("keys: %v", err)
	}
	if len(obs) != 1 {
		t.Fatalf("1건을 기대했으나 %d건: %+v", len(obs), obs)
	}
	if obs[0].MountKey != Key("p", nfsProvisioner) || obs[0].Result != "fail" || obs[0].Method != MethodMigrationMount {
		t.Fatalf("관측이 다르다: %+v", obs[0])
	}
	if !strings.Contains(obs[0].Reason, "exit status 32") {
		t.Fatalf("사유가 빠졌다: %q", obs[0].Reason)
	}
}

// Running 파드가 마운트한 PVC 들의 키(성공 근거로 기록할 대상).
func TestPodMountKeys(t *testing.T) {
	cs := hubFixture()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "w", Name: "stage"}, Spec: corev1.PodSpec{
		Volumes: []corev1.Volume{
			{Name: "d", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}},
			{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		}}}
	keys, err := PodMountKeys(context.Background(), cs, pod)
	if err != nil {
		t.Fatalf("keys: %v", err)
	}
	if len(keys) != 1 || keys[0] != Key("p", nfsProvisioner) {
		t.Fatalf("PVC 키만 나와야 한다: %+v", keys)
	}
}

// 허브 기록은 POST 로 보내고, 200 이 아니면 오류다.
func TestSubmitHubEvidence(t *testing.T) {
	var got hubPayload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/mount-evidence" || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"stored":1}`))
	}))
	t.Cleanup(srv.Close)

	obs := []Observation{{MountKey: "p-x", Result: "ok", Method: MethodMigrationMount, Reason: "stage pod Running"}}
	if err := SubmitHubEvidence(context.Background(), srv.URL, "gpu-node3", obs); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if got.NodeName != "gpu-node3" || len(got.Evidence) != 1 || got.Evidence[0].Result != "ok" {
		t.Fatalf("허브가 받은 값이 다르다: %+v", got)
	}

	// 노드나 관측이 비면 보내지 않는다(빈 기록을 만들지 않는다).
	if err := SubmitHubEvidence(context.Background(), srv.URL, "", obs); err != nil {
		t.Fatalf("빈 노드에서 오류: %v", err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "missing required fields", http.StatusBadRequest)
	}))
	t.Cleanup(bad.Close)
	if err := SubmitHubEvidence(context.Background(), bad.URL, "n", obs); err == nil {
		t.Fatal("400 을 오류로 보지 않았다")
	}
}

func TestHubEndpointAndSwitch(t *testing.T) {
	t.Setenv("INSIGHT_HUB_HTTP_ENDPOINT", "http://hub:8081/")
	if got := HubEndpoint(); got != "http://hub:8081" {
		t.Fatalf("끝 슬래시를 떼지 못했다: %q", got)
	}
	t.Setenv("INSIGHT_HUB_HTTP_ENDPOINT", "")
	if HubEndpoint() != defaultHubHTTPEndpoint {
		t.Fatalf("기본 주소가 아니다: %q", HubEndpoint())
	}
	t.Setenv("MOUNT_EVIDENCE_HUB_ENABLED", "false")
	if HubEnabled() {
		t.Fatal("끄지 못했다")
	}
	t.Setenv("MOUNT_EVIDENCE_HUB_ENABLED", "")
	if !HubEnabled() {
		t.Fatal("기본은 켬이어야 한다")
	}
}
