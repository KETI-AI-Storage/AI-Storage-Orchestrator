package controller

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
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/mountkey"
	"ai-storage-orchestrator/pkg/types"
)

// v2.13: 이동이 곧 마운트 확인이다. 결과를 허브에 남기고, FailedMount 면 stage timeout 을 기다리지 않는다.

const meProvisioner = "cluster.local/nfs-subdir-external-provisioner"

func mountEvidenceFixture(extra ...runtime.Object) *fake.Clientset {
	objs := []runtime.Object{
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node3"}},
		&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-1"}, Spec: corev1.PersistentVolumeSpec{StorageClassName: "storage-nvme"}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "storage-nvme"}, Provisioner: meProvisioner},
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "w", Name: "data"},
			Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "pv-1"}},
	}
	objs = append(objs, extra...)
	return fake.NewSimpleClientset(objs...)
}

func stagePod(phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "w", Name: "stage-pod"},
		Spec: corev1.PodSpec{NodeName: "gpu-node3", Volumes: []corev1.Volume{
			{Name: "d", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}}}},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func meJob() *MigrationJob {
	return &MigrationJob{ID: "migration-test", Request: &types.MigrationRequest{PodNamespace: "w", TargetNode: "gpu-node3"}}
}

// 허브 기록을 받는 서버를 세우고 그 주소를 쓰게 한다.
func hubRecorder(t *testing.T) *[]map[string]interface{} {
	t.Helper()
	got := &[]map[string]interface{}{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		*got = append(*got, body)
		_, _ = w.Write([]byte(`{"stored":1}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("INSIGHT_HUB_HTTP_ENDPOINT", srv.URL)
	return got
}

// 파드가 Running 이면 그 PVC 키들을 ok 로 허브에 남긴다(한 번만).
func TestStageMountEvidenceRecordsOkOnce(t *testing.T) {
	got := hubRecorder(t)
	cs := mountEvidenceFixture()
	mc := NewMigrationController(k8s.NewClientWithClientset(cs, nil), nil, NewStageExecutionPlanStore())
	done := false
	if err := mc.checkStageMountEvidence(meJob(), stagePod(corev1.PodRunning), &done); err != nil {
		t.Fatalf("Running 파드에서 오류: %v", err)
	}
	if !done {
		t.Fatal("판정을 끝으로 표시하지 않았다")
	}
	if len(*got) != 1 {
		t.Fatalf("허브 기록 1건을 기대했으나 %d건: %+v", len(*got), *got)
	}
	body := (*got)[0]
	if body["node_name"] != "gpu-node3" {
		t.Fatalf("노드가 다르다: %+v", body)
	}
	ev, _ := body["evidence"].([]interface{})
	if len(ev) != 1 {
		t.Fatalf("관측 1건을 기대: %+v", body)
	}
	first, _ := ev[0].(map[string]interface{})
	if first["result"] != "ok" || first["method"] != mountkey.MethodMigrationMount ||
		first["mount_key"] != mountkey.Key("p", meProvisioner) {
		t.Fatalf("관측 내용이 다르다: %+v", first)
	}
}

// 아직 Pending 이고 이벤트도 없으면 판정하지 않는다(모르는 것을 기록하지 않는다).
func TestStageMountEvidenceWaitsWhilePending(t *testing.T) {
	got := hubRecorder(t)
	cs := mountEvidenceFixture()
	mc := NewMigrationController(k8s.NewClientWithClientset(cs, nil), nil, NewStageExecutionPlanStore())
	done := false
	if err := mc.checkStageMountEvidence(meJob(), stagePod(corev1.PodPending), &done); err != nil {
		t.Fatalf("Pending 파드에서 오류: %v", err)
	}
	if done || len(*got) != 0 {
		t.Fatalf("아직 모르는데 기록했다: done=%v got=%+v", done, *got)
	}
}

// FailedMount 가 있으면 즉시 오류로 끝내고, 노드 라벨 fail 과 허브 fail 을 남긴다.
func TestStageMountEvidenceFailsFastOnFailedMount(t *testing.T) {
	got := hubRecorder(t)
	cs := mountEvidenceFixture(&corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "e1", Namespace: "w"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "stage-pod"},
		Reason:         "FailedMount", Message: `MountVolume.SetUp failed for volume "pv-1" : mount failed: exit status 32`,
	})
	mc := NewMigrationController(k8s.NewClientWithClientset(cs, nil), nil, NewStageExecutionPlanStore())
	done := false
	err := mc.checkStageMountEvidence(meJob(), stagePod(corev1.PodPending), &done)
	if err == nil {
		t.Fatal("FailedMount 인데 오류를 돌려주지 않았다(stage timeout 까지 기다린다)")
	}
	if !strings.Contains(err.Error(), "mount check failed") || !strings.Contains(err.Error(), "gpu-node3") {
		t.Fatalf("오류 내용이 다르다: %v", err)
	}
	if !done {
		t.Fatal("판정을 끝으로 표시하지 않았다")
	}
	if len(*got) != 1 {
		t.Fatalf("허브 실패 기록이 없다: %+v", *got)
	}
	ev, _ := (*got)[0]["evidence"].([]interface{})
	first, _ := ev[0].(map[string]interface{})
	if first["result"] != "fail" || !strings.Contains(first["reason"].(string), "exit status 32") {
		t.Fatalf("실패 관측이 다르다: %+v", first)
	}
	// v2.9 노드 라벨 피드백도 그대로 남는다.
	node, err := cs.CoreV1().Nodes().Get(context.Background(), "gpu-node3", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	if node.Labels[mountkey.LabelPrefix+mountkey.Key("p", meProvisioner)] != "fail" {
		t.Fatalf("노드 라벨 피드백이 사라졌다: %+v", node.Labels)
	}
}

// 허브가 꺼져 있으면 기록하지 않지만 판정(즉시 실패)은 그대로다.
func TestStageMountEvidenceHubDisabled(t *testing.T) {
	got := hubRecorder(t)
	t.Setenv("MOUNT_EVIDENCE_HUB_ENABLED", "false")
	cs := mountEvidenceFixture()
	mc := NewMigrationController(k8s.NewClientWithClientset(cs, nil), nil, NewStageExecutionPlanStore())
	done := false
	if err := mc.checkStageMountEvidence(meJob(), stagePod(corev1.PodRunning), &done); err != nil {
		t.Fatalf("오류: %v", err)
	}
	if len(*got) != 0 {
		t.Fatalf("끈 상태에서 기록했다: %+v", *got)
	}
}
