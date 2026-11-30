package mountprobe

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"ai-storage-orchestrator/pkg/mountkey"
)

const prov = "cluster.local/nfs-subdir-external-provisioner"

func testCfg() Config {
	return Config{Namespace: "ai-storage-workloads", Image: "busybox:1.36", Timeout: 6 * time.Second, Interval: 24 * time.Hour, Enabled: true}
}

func pv(name, class string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{StorageClassName: class}}
}

func pvc(ns, name, class, volume string, phase corev1.PersistentVolumeClaimPhase, modes ...corev1.PersistentVolumeAccessMode) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class, VolumeName: volume, AccessModes: modes},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: phase},
	}
}

// 실증과 같은 모양: RWX 2개(Bound) + Pending RWX 1개 + RWO checkpoint 2개 + 다른 네임스페이스 RWX 1개.
func fieldLike() []runtime.Object {
	return []runtime.Object{
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "storage-nvme"}, Provisioner: prov},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "storage-hdd"}, Provisioner: prov},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "checkpoint-immediate"}, Provisioner: prov},
		pv("pv-nvme", "storage-nvme"), pv("pv-hdd", "storage-hdd"), pv("pv-ckpt", "checkpoint-immediate"), pv("pv-other", "storage-nvme"),
		pvc("ai-storage-workloads", "ai-storage-tier-nvme", "storage-nvme", "pv-nvme", corev1.ClaimBound, corev1.ReadWriteMany),
		pvc("ai-storage-workloads", "ai-storage-tier-hdd", "storage-hdd", "pv-hdd", corev1.ClaimBound, corev1.ReadWriteMany),
		pvc("ai-storage-workloads", "ai-storage-shared-pvc", "storage-nvme", "", corev1.ClaimPending, corev1.ReadWriteMany),
		pvc("ai-storage-workloads", "checkpoint-x-1", "checkpoint-immediate", "pv-ckpt", corev1.ClaimBound, corev1.ReadWriteOnce),
		pvc("other-ns", "shared-rwx", "storage-nvme", "pv-other", corev1.ClaimBound, corev1.ReadWriteMany),
	}
}

// PVC 선택 규칙: 워크로드 네임스페이스의 Bound RWX 만. Pending·RWO·다른 네임스페이스는 절대 쓰지 않는다.
func TestSelectPVCUsesOnlyBoundRWXInWorkloadNamespace(t *testing.T) {
	cs := fake.NewSimpleClientset(fieldLike()...)
	key := mountkey.Key("p", prov)
	got, why := SelectPVC(context.Background(), cs, testCfg(), key)
	if got == nil {
		t.Fatalf("Bound RWX PVC 를 찾지 못했다: %s", why)
	}
	if got.PVC != "ai-storage-tier-hdd" && got.PVC != "ai-storage-tier-nvme" {
		t.Fatalf("허용되지 않은 PVC 를 골랐다: %+v", got)
	}
	if strings.HasPrefix(got.PVC, "checkpoint") {
		t.Fatalf("RWO checkpoint PVC 를 골랐다: %+v", got)
	}
}

// RWO 만 있으면 확인하지 않고 사유를 남긴다(마운트하지 않는다).
func TestSelectPVCRefusesWhenOnlyRWO(t *testing.T) {
	cs := fake.NewSimpleClientset(
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "checkpoint-immediate"}, Provisioner: prov},
		pv("pv-ckpt", "checkpoint-immediate"),
		pvc("ai-storage-workloads", "checkpoint-x-1", "checkpoint-immediate", "pv-ckpt", corev1.ClaimBound, corev1.ReadWriteOnce),
	)
	got, why := SelectPVC(context.Background(), cs, testCfg(), mountkey.Key("p", prov))
	if got != nil {
		t.Fatalf("RWO 뿐인데 PVC 를 골랐다: %+v", got)
	}
	if !strings.Contains(why, "ReadWriteOnce") {
		t.Fatalf("사유에 RWO 를 쓰지 않는다는 말이 없다: %s", why)
	}
}

// Pending PVC(ai-storage-shared-pvc)는 건너뛴다.
func TestSelectPVCSkipsPending(t *testing.T) {
	cs := fake.NewSimpleClientset(
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "storage-nvme"}, Provisioner: prov},
		pvc("ai-storage-workloads", "ai-storage-shared-pvc", "storage-nvme", "", corev1.ClaimPending, corev1.ReadWriteMany),
	)
	got, why := SelectPVC(context.Background(), cs, testCfg(), mountkey.Key("p", prov))
	if got != nil {
		t.Fatalf("Pending PVC 를 골랐다: %+v", got)
	}
	if !strings.Contains(why, "Bound 아닌") {
		t.Fatalf("사유에 Pending 건너뜀이 없다: %s", why)
	}
}

// 확인 파드 명세 규칙(사용자 요구 2번)을 그대로 고정한다.
func TestBuildPodRules(t *testing.T) {
	cfg := testCfg()
	p := BuildPod(cfg, "gpu-node3", ProbeTarget{PVC: "ai-storage-tier-nvme", MountKey: mountkey.Key("p", prov)}, "ab12cd34")

	if p.Namespace != "ai-storage-workloads" {
		t.Fatalf("네임스페이스가 다르다: %s", p.Namespace)
	}
	if len(p.Name) > 63 {
		t.Fatalf("파드 이름이 63자를 넘는다: %s(%d)", p.Name, len(p.Name))
	}
	if p.Spec.NodeName != "gpu-node3" {
		t.Fatalf("nodeName 고정이 아니다: %+v", p.Spec)
	}
	if p.Spec.SchedulerName == "ai-storage-scheduler" {
		t.Fatalf("ai-storage-scheduler 를 경유한다: %s", p.Spec.SchedulerName)
	}
	if p.Labels[InjectionDisabledLabel] != "disabled" {
		t.Fatalf("웹훅 주입 제외 라벨이 없다: %+v", p.Labels)
	}
	if p.Labels[DiagExcludeLabel] != "true" {
		t.Fatalf("진단 제외 라벨이 없다: %+v", p.Labels)
	}
	for k := range p.Labels {
		if strings.HasPrefix(k, "kueue.x-k8s.io/") {
			t.Fatalf("Kueue 라벨이 붙었다: %s", k)
		}
	}
	if p.Spec.RestartPolicy != corev1.RestartPolicyNever || p.Spec.ActiveDeadlineSeconds == nil {
		t.Fatalf("한 번만 돌고 끝나는 파드가 아니다: %+v", p.Spec)
	}
	c := p.Spec.Containers[0]
	if c.Image != "busybox:1.36" {
		t.Fatalf("반입 이미지를 쓰지 않는다: %s", c.Image)
	}
	// 실증은 오프라인이다. 반입된 이미지를 쓰고 레지스트리를 때리지 않아야 한다.
	if c.ImagePullPolicy != corev1.PullIfNotPresent {
		t.Fatalf("imagePullPolicy 가 IfNotPresent 가 아니다: %s", c.ImagePullPolicy)
	}
	cmd := strings.Join(c.Command, " ")
	if !strings.Contains(cmd, "stat") {
		t.Fatalf("stat 만 하지 않는다: %q", cmd)
	}
	for _, bad := range []string{"dd", "cp ", "rm ", ">", "touch", "mkdir"} {
		if strings.Contains(cmd, bad) {
			t.Fatalf("읽기 전용 확인이 아니다(%q): %q", bad, cmd)
		}
	}
	if got := c.Resources.Requests.Cpu().String(); got != "10m" {
		t.Fatalf("cpu 요청이 10m 이 아니다: %s", got)
	}
	if got := c.Resources.Requests.Memory().String(); got != "16Mi" {
		t.Fatalf("memory 요청이 16Mi 가 아니다: %s", got)
	}
	for name := range c.Resources.Requests {
		if strings.Contains(string(name), "gpu") {
			t.Fatalf("GPU 를 요청한다: %+v", c.Resources.Requests)
		}
	}
	for name := range c.Resources.Limits {
		if strings.Contains(string(name), "gpu") {
			t.Fatalf("GPU 를 제한에 넣었다: %+v", c.Resources.Limits)
		}
	}
	if len(c.VolumeMounts) != 1 || !c.VolumeMounts[0].ReadOnly {
		t.Fatalf("읽기 전용 마운트가 아니다: %+v", c.VolumeMounts)
	}
	v := p.Spec.Volumes[0]
	if v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "ai-storage-tier-nvme" || !v.PersistentVolumeClaim.ReadOnly {
		t.Fatalf("기존 PVC 를 읽기 전용으로 쓰지 않는다: %+v", v)
	}
	if v.EmptyDir != nil || v.HostPath != nil {
		t.Fatalf("다른 볼륨을 만든다: %+v", v)
	}
}

// 성공 경로: 파드가 Succeeded 면 ok 이고, 판정 뒤 파드는 지워진다.
func TestProbeOkDeletesPod(t *testing.T) {
	cs := fake.NewSimpleClientset(fieldLike()...)
	cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
		p.Status.Phase = corev1.PodSucceeded
		return false, nil, nil
	})
	res := Probe(context.Background(), cs, testCfg(), "gpu-node3", mountkey.Key("p", prov), "run1")
	if res.Result != "ok" || res.Method != MethodProbePod {
		t.Fatalf("성공으로 판정하지 않았다: %+v", res)
	}
	if _, err := cs.CoreV1().Pods("ai-storage-workloads").Get(context.Background(), res.Pod, metav1.GetOptions{}); err == nil {
		t.Fatalf("확인 파드를 지우지 않았다: %s", res.Pod)
	}
	deleted := false
	for _, a := range cs.Actions() {
		if a.GetVerb() == "delete" && a.GetResource().Resource == "pods" {
			deleted = true
		}
	}
	if !deleted {
		t.Fatal("삭제를 호출하지 않았다")
	}
}

// FailedMount 이벤트가 있으면 fail 이다(그 노드는 목적지에서 제외된다).
func TestProbeFailOnFailedMount(t *testing.T) {
	objs := append(fieldLike(), &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: "ai-storage-workloads", Name: "e1"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: PodName("gpu-node1", mountkey.Key("p", prov), "run2")},
		Reason:         "FailedMount", Message: "MountVolume.SetUp failed: mount failed: exit status 32",
	})
	cs := fake.NewSimpleClientset(objs...)
	res := Probe(context.Background(), cs, testCfg(), "gpu-node1", mountkey.Key("p", prov), "run2")
	if res.Result != "fail" {
		t.Fatalf("FailedMount 를 실패로 판정하지 않았다: %+v", res)
	}
	if !strings.Contains(res.Reason, "exit status 32") || !strings.Contains(res.Reason, "FailedMount") {
		t.Fatalf("사유가 전달되지 않았다: %s", res.Reason)
	}
}

// 볼륨을 붙이지 못한 이벤트(FailedAttachVolume)도 실패로 본다.
func TestProbeFailOnFailedAttachVolume(t *testing.T) {
	objs := append(fieldLike(), &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: "ai-storage-workloads", Name: "e2"},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: PodName("gpu-node1", mountkey.Key("p", prov), "run5")},
		Reason:         "FailedAttachVolume", Message: "AttachVolume.Attach failed for volume",
	})
	cs := fake.NewSimpleClientset(objs...)
	res := Probe(context.Background(), cs, testCfg(), "gpu-node1", mountkey.Key("p", prov), "run5")
	if res.Result != "fail" || !strings.Contains(res.Reason, "FailedAttachVolume") {
		t.Fatalf("attach 실패를 실패로 보지 않았다: %+v", res)
	}
}

// 판정하지 못하면 unknown 이다(성공도 실패도 아니다) — 시간 초과.
func TestProbeTimeoutIsUnknown(t *testing.T) {
	cfg := testCfg()
	cfg.Timeout = 3 * time.Second
	cs := fake.NewSimpleClientset(fieldLike()...)
	res := Probe(context.Background(), cs, cfg, "gpu-node3", mountkey.Key("p", prov), "run3")
	if res.Result != "unknown" || !strings.Contains(res.Reason, "시간 초과") {
		t.Fatalf("시간 초과를 unknown 으로 두지 않았다: %+v", res)
	}
}

// 쓸 수 있는 PVC 가 없으면 파드를 만들지 않고 unknown 이다.
func TestProbeWithoutUsablePVCCreatesNothing(t *testing.T) {
	cs := fake.NewSimpleClientset(
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "checkpoint-immediate"}, Provisioner: prov},
		pv("pv-ckpt", "checkpoint-immediate"),
		pvc("ai-storage-workloads", "checkpoint-x-1", "checkpoint-immediate", "pv-ckpt", corev1.ClaimBound, corev1.ReadWriteOnce),
	)
	res := Probe(context.Background(), cs, testCfg(), "gpu-node3", mountkey.Key("p", prov), "run4")
	if res.Result != "unknown" {
		t.Fatalf("확인 불가를 unknown 으로 두지 않았다: %+v", res)
	}
	for _, a := range cs.Actions() {
		if a.GetVerb() == "create" && a.GetResource().Resource == "pods" {
			t.Fatal("쓸 PVC 가 없는데 확인 파드를 만들었다")
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	t.Setenv("MOUNT_PROBE_NAMESPACE", "")
	t.Setenv("MOUNT_PROBE_IMAGE", "")
	t.Setenv("MOUNT_PROBE_INTERVAL", "")
	c := ConfigFromEnv()
	if c.Namespace != "ai-storage-workloads" || c.Image != "busybox:1.36" || c.Interval != 24*time.Hour || !c.Enabled {
		t.Fatalf("기본값이 다르다: %+v", c)
	}
	t.Setenv("MOUNT_PROBE_NAMESPACE", "ns2")
	t.Setenv("MOUNT_PROBE_IMAGE", "img:1")
	t.Setenv("MOUNT_PROBE_INTERVAL", "6h")
	t.Setenv("MOUNT_PROBE_ENABLED", "false")
	c = ConfigFromEnv()
	if c.Namespace != "ns2" || c.Image != "img:1" || c.Interval != 6*time.Hour || c.Enabled {
		t.Fatalf("환경변수가 반영되지 않았다: %+v", c)
	}
}
