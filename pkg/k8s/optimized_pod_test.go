package k8s

import (
	"context"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"ai-storage-orchestrator/pkg/types"
)

func optVolCount(pod *corev1.Pod, name string) int {
	n := 0
	for _, v := range pod.Spec.Volumes {
		if v.Name == name {
			n++
		}
	}
	return n
}

// TestCreateOptimizedPodOnceConcurrent는 여러 복구 루프가 같은 stage Pod를 한 번만 생성하는지 검증한다.
func TestCreateOptimizedPodOnceConcurrent(t *testing.T) {
	ctx := context.Background()
	clientset := k8sfake.NewSimpleClientset()
	client := NewClientWithClientset(clientset, nil)
	original := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "source", Namespace: "ml"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "worker", Image: "busybox"}}},
	}
	states := []types.ContainerState{{Name: "worker", State: "running", ShouldMigrate: true}}
	errors := make(chan error, 2)
	var waitGroup sync.WaitGroup
	for index := 0; index < 2; index++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			_, err := client.CreateOptimizedPodOnce(ctx, original, "node-target", states, "", "", "migration-stage-fixed")
			errors <- err
		}()
	}
	waitGroup.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	pods, err := clientset.CoreV1().Pods("ml").List(ctx, metav1.ListOptions{})
	if err != nil || len(pods.Items) != 1 {
		t.Fatalf("stage Pod가 중복 생성됨: pods=%#v err=%v", pods.Items, err)
	}
}

func optContainerNames(pod *corev1.Pod) []string {
	out := make([]string, 0, len(pod.Spec.Containers))
	for _, c := range pod.Spec.Containers {
		out = append(out, c.Name)
	}
	return out
}

// TestBuildOptimizedPodSpec_ExcludesCompletedContainers locks in the core optimization
// behind the project's 50%/40% claim: only ShouldMigrate containers are carried over,
// so completed containers (and their resource requests) are dropped on the target node.
func TestBuildOptimizedPodSpec_ExcludesCompletedContainers(t *testing.T) {
	original := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo", Namespace: "ai-storage-workloads"},
		Spec: corev1.PodSpec{
			NodeName: "gpu-server-03",
			Containers: []corev1.Container{
				{Name: "completed-step", Image: "busybox"},
				{Name: "running-step", Image: "busybox"},
			},
		},
	}
	states := []types.ContainerState{
		{Name: "completed-step", State: "completed", ShouldMigrate: false},
		{Name: "running-step", State: "running", ShouldMigrate: true},
	}

	opt := buildOptimizedPodSpec(original, "csd-server-01", states, "checkpoint-demo", "/data")

	if got := optContainerNames(opt); len(got) != 1 || got[0] != "running-step" {
		t.Fatalf("optimized containers = %v, want [running-step] (completed-step excluded)", got)
	}
	if opt.Spec.NodeName != "csd-server-01" {
		t.Errorf("NodeName = %q, want csd-server-01", opt.Spec.NodeName)
	}
	if opt.Labels["migration.ai-storage/job"] != "true" || opt.Labels["migration.ai-storage/original-pod"] != "demo" {
		t.Errorf("migration labels not set correctly: %v", opt.Labels)
	}
	if n := optVolCount(opt, "checkpoint-volume"); n != 1 {
		t.Errorf("checkpoint-volume count = %d, want 1", n)
	}
}

// TestBuildOptimizedPodSpec_StripsNodePlacementConstraints locks in the relocation
// fix (#15): a forced migration sets Spec.NodeName to the chosen target, which
// bypasses the scheduler. Node-placement constraints inherited from the source pod
// (NodeSelector — including the kubernetes.io/hostname pin — and NodeAffinity) can
// then ONLY make the target kubelet reject the pod with a NodeAffinity/selector
// mismatch; they can never help, since NodeName already fixes placement. So they
// must be stripped. Capability is still enforced by the pod's resource requests,
// and tolerations are kept so target-node taints are still tolerated.
func TestBuildOptimizedPodSpec_StripsNodePlacementConstraints(t *testing.T) {
	original := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pinned", Namespace: "ai-storage-workloads"},
		Spec: corev1.PodSpec{
			NodeName: "gpu-server-03",
			NodeSelector: map[string]string{
				corev1.LabelHostname: "gpu-server-03",
				"nvidia.com/gpu":     "present",
			},
			Affinity: &corev1.Affinity{
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{{
							MatchExpressions: []corev1.NodeSelectorRequirement{{
								Key:      corev1.LabelHostname,
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"gpu-server-03"},
							}},
						}},
					},
				},
			},
			Tolerations: []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}},
			Containers:  []corev1.Container{{Name: "train", Image: "busybox"}},
		},
	}
	states := []types.ContainerState{{Name: "train", State: "running", ShouldMigrate: true}}

	opt := buildOptimizedPodSpec(original, "csd-server-01", states, "", "")

	if opt.Spec.NodeName != "csd-server-01" {
		t.Fatalf("NodeName = %q, want csd-server-01", opt.Spec.NodeName)
	}
	if len(opt.Spec.NodeSelector) != 0 {
		t.Errorf("NodeSelector leaked to migrated pod: %v (must be cleared; NodeName is authoritative)", opt.Spec.NodeSelector)
	}
	if opt.Spec.Affinity != nil && opt.Spec.Affinity.NodeAffinity != nil {
		t.Errorf("NodeAffinity leaked to migrated pod: %+v (pins to source node)", opt.Spec.Affinity.NodeAffinity)
	}
	if len(opt.Spec.Tolerations) != 1 {
		t.Errorf("Tolerations = %v, want preserved (needed to tolerate target taints)", opt.Spec.Tolerations)
	}
}

// TestBuildOptimizedPodSpec_NoDuplicateCheckpointVolumeOnReMigration locks in the
// re-migration safety: migrating a pod that ALREADY carries a checkpoint-volume (i.e.
// it is itself a prior migration product) must NOT yield a duplicate volume, which the
// API server rejects with `spec.volumes[N].name: Duplicate value: "checkpoint-volume"`.
// The surviving volume must reference the fresh checkpoint PVC, not the stale inherited one.
func TestBuildOptimizedPodSpec_NoDuplicateCheckpointVolumeOnReMigration(t *testing.T) {
	original := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "demo-migrated-aaa", Namespace: "ai-storage-workloads"},
		Spec: corev1.PodSpec{
			NodeName: "gpu-server-03",
			Containers: []corev1.Container{{
				Name:  "running-step",
				Image: "busybox",
				VolumeMounts: []corev1.VolumeMount{
					{Name: "checkpoint-volume", MountPath: "/migration-checkpoint"},
				},
			}},
			Volumes: []corev1.Volume{{
				Name: "checkpoint-volume",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "stale-checkpoint"},
				},
			}},
		},
	}
	states := []types.ContainerState{{Name: "running-step", State: "running", ShouldMigrate: true}}

	opt := buildOptimizedPodSpec(original, "csd-server-01", states, "fresh-checkpoint", "/data")

	if n := optVolCount(opt, "checkpoint-volume"); n != 1 {
		t.Fatalf("checkpoint-volume count = %d, want exactly 1 (re-migration must not duplicate)", n)
	}
	for _, v := range opt.Spec.Volumes {
		if v.Name == "checkpoint-volume" {
			if v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "fresh-checkpoint" {
				t.Errorf("checkpoint-volume claim = %+v, want ClaimName=fresh-checkpoint", v.PersistentVolumeClaim)
			}
		}
	}
}

// 이동된 파드는 같은 trace 로 스냅샷을 계속 보내야 한다.
// 원본 애노테이션과 io-observer native sidecar 는 한 번만 가져간다. 체크포인트는 워크로드 컨테이너에만 붙는다.
func TestBuildOptimizedPodSpec_KeepsTraceAndIOObserverSidecar(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	fieldEnv := func(name, path string) corev1.EnvVar {
		return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: path}}}
	}
	original := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "train", Namespace: "ml",
			Labels:      map[string]string{"keti.apollo/io-observer": "enabled"},
			Annotations: map[string]string{"keti.apollo/trace-id": "tr-1", "keti.apollo/volume-mounts": `[{"pvc":"data","mount_path":"/data"}]`}},
		Spec: corev1.PodSpec{
			NodeName: "node-a",
			InitContainers: []corev1.Container{{Name: "keti-io-observer", Image: "io-observer", RestartPolicy: &always,
				Env:          []corev1.EnvVar{fieldEnv("POD_NAME", "metadata.name"), fieldEnv("POD_UID", "metadata.uid"), fieldEnv("NODE_NAME", "spec.nodeName")},
				VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data", ReadOnly: true}, {Name: "keti-podinfo", MountPath: "/etc/keti-podinfo", ReadOnly: true}}}},
			Containers: []corev1.Container{
				{Name: "main", Image: "train", VolumeMounts: []corev1.VolumeMount{{Name: "data", MountPath: "/data"}}},
				{Name: "insight-trace", Image: "insight-trace"},
			},
			Volumes: []corev1.Volume{
				{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}},
				{Name: "keti-podinfo", VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{}}},
			},
		},
	}
	states := []types.ContainerState{{Name: "main", State: "running", ShouldMigrate: true}, {Name: "insight-trace", State: "running", ShouldMigrate: true}}
	opt := buildOptimizedPodSpec(original, "node-b", states, "checkpoint-train", "/output")

	if opt.Annotations["keti.apollo/trace-id"] != "tr-1" || opt.Annotations["keti.apollo/volume-mounts"] == "" {
		t.Fatalf("trace/connection annotations lost: %v", opt.Annotations)
	}
	if len(opt.Spec.InitContainers) != 1 || opt.Spec.InitContainers[0].Name != "keti-io-observer" {
		t.Fatalf("io-observer native sidecar must be carried exactly once: %+v", opt.Spec.InitContainers)
	}
	for _, m := range opt.Spec.InitContainers[0].VolumeMounts {
		if m.Name == "checkpoint-volume" {
			t.Fatalf("checkpoint must not be mounted into the sidecar")
		}
	}
	if optVolCount(opt, "keti-podinfo") != 1 || optVolCount(opt, "data") != 1 || optVolCount(opt, "checkpoint-volume") != 1 {
		t.Fatalf("volumes: %+v", opt.Spec.Volumes)
	}
	if got := optContainerNames(opt); len(got) != 2 {
		t.Fatalf("running containers (incl. insight-trace) must be kept: %v", got)
	}
	var cp string
	for _, m := range opt.Spec.Containers[0].VolumeMounts {
		if m.Name == "checkpoint-volume" {
			cp = m.MountPath
		}
	}
	if cp != "/output" {
		t.Fatalf("checkpoint mount path = %q, want /output (stage path)", cp)
	}
	if _, ok := opt.Labels["keti.apollo/io-observer"]; ok {
		t.Fatalf("labels are not expected to be copied (selector isolation): %v", opt.Labels)
	}
}
