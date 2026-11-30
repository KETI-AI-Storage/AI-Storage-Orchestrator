package k8s

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"ai-storage-orchestrator/pkg/types"
)

func originalTrainingJob() *batchv1.Job {
	backoff := int32(0)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e-r1-train", Namespace: "ws", UID: "job-uid-1",
			Labels:      map[string]string{KueueQueueLabel: "ai-storage-queue", "app.kubernetes.io/name": "pipeline", "kueue.x-k8s.io/priority-class": "high", "kueue.x-k8s.io/managed": "true"},
			Annotations: map[string]string{"keti.apollo/trace-id": "tr-a", "batch.kubernetes.io/job-tracking": ""}},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoff,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
					"app.kubernetes.io/name": "pipeline", "keti.apollo/io-observer": "enabled",
					"batch.kubernetes.io/controller-uid": "job-uid-1", "controller-uid": "job-uid-1", "job-name": "e2e-r1-train", "batch.kubernetes.io/job-name": "e2e-r1-train",
				}},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					NodeSelector:  map[string]string{"keti.io/gpu": "true"},
					Containers: []corev1.Container{
						{Name: "training", Image: "train:1", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2")}},
							VolumeMounts: []corev1.VolumeMount{{Name: "ai-storage", MountPath: "/data/tier-nvme"}}},
						{Name: "prep", Image: "prep:1", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}},
					},
					Volumes: []corev1.Volume{{Name: "ai-storage", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "pvc"}}}},
				},
			},
		},
	}
}

func stagePodFrom(job *batchv1.Job) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "e2e-r1-train-abc", Namespace: "ws", Annotations: map[string]string{
		"keti.apollo/trace-id": "tr-a", "ai-storage.keti/stage": "output", "migration.ai-storage/id": "migration-1",
		"migration.ai-storage/target-uid": string(job.UID), "kubernetes.io/psp": "x",
	}}}
}

func TestBuildMigratedKueueJob(t *testing.T) {
	original := originalTrainingJob()
	states := []types.ContainerState{{Name: "training", ShouldMigrate: true}, {Name: "prep", ShouldMigrate: false}, {Name: "insight-trace", ShouldMigrate: true}}
	job, err := BuildMigratedKueueJob(original, stagePodFrom(original), "w2", states, "checkpoint-x", "/output", "keti-migration-abc-output", "rsv-1")
	if err != nil {
		t.Fatal(err)
	}
	if job.Name != "keti-migration-abc-output" || job.Namespace != "ws" {
		t.Fatalf("name=%s/%s", job.Namespace, job.Name)
	}
	if job.Labels[KueueQueueLabel] != "ai-storage-queue" || job.Labels["kueue.x-k8s.io/priority-class"] != "high" {
		t.Fatalf("queue/priority labels missing: %v", job.Labels)
	}
	if _, ok := job.Labels["kueue.x-k8s.io/managed"]; ok {
		t.Fatalf("Kueue-owned labels must not be copied: %v", job.Labels)
	}
	if job.Spec.Suspend == nil || !*job.Spec.Suspend {
		t.Fatalf("moved Job must be created suspended so Kueue admits it")
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Fatalf("backoffLimit must follow the original")
	}
	tpl := job.Spec.Template
	for _, k := range []string{"batch.kubernetes.io/controller-uid", "controller-uid", "job-name", "batch.kubernetes.io/job-name"} {
		if _, ok := tpl.Labels[k]; ok {
			t.Fatalf("Job controller label %s must not be copied into the template", k)
		}
	}
	if tpl.Labels["keti.apollo/io-observer"] != "enabled" || tpl.Labels["migration.ai-storage/job"] != "true" || tpl.Labels[ReservationPodLabel] != "rsv-1" {
		t.Fatalf("template labels=%v", tpl.Labels)
	}
	if tpl.Annotations["keti.apollo/trace-id"] != "tr-a" || tpl.Annotations["ai-storage.keti/stage"] != "output" || tpl.Annotations["migration.ai-storage/target-uid"] != "job-uid-1" {
		t.Fatalf("template annotations=%v (training_op and the e2e harness follow these)", tpl.Annotations)
	}
	if job.Annotations["keti.apollo/trace-id"] != "tr-a" || job.Annotations["migration.ai-storage/id"] != "migration-1" {
		t.Fatalf("job annotations=%v", job.Annotations)
	}
	if _, ok := job.Annotations["kubernetes.io/psp"]; ok {
		t.Fatalf("unrelated pod annotations must not be copied to the Job")
	}
	spec := tpl.Spec
	if spec.NodeName != "" {
		t.Fatalf("nodeName must not pin the pod (the scheduler places it under Kueue)")
	}
	if spec.SchedulerName != "ai-storage-scheduler" {
		t.Fatalf("schedulerName=%q", spec.SchedulerName)
	}
	if len(spec.NodeSelector) != 0 {
		t.Fatalf("source node selector must be replaced by the destination affinity: %v", spec.NodeSelector)
	}
	terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 || len(terms[0].MatchFields) != 1 || terms[0].MatchFields[0].Key != "metadata.name" || terms[0].MatchFields[0].Values[0] != "w2" {
		t.Fatalf("required node affinity to w2 missing: %+v", terms)
	}
	if len(spec.Containers) != 1 || spec.Containers[0].Name != "training" {
		t.Fatalf("containers=%v (completed 'prep' excluded; webhook sidecars are re-injected, not copied)", spec.Containers)
	}
	foundMount := false
	for _, m := range spec.Containers[0].VolumeMounts {
		if m.Name == "checkpoint-volume" && m.MountPath == "/output" {
			foundMount = true
		}
	}
	if !foundMount {
		t.Fatalf("checkpoint mount missing: %v", spec.Containers[0].VolumeMounts)
	}
}

func TestBuildMigratedKueueJobRequiresQueueLabel(t *testing.T) {
	original := originalTrainingJob()
	delete(original.Labels, KueueQueueLabel)
	_, err := BuildMigratedKueueJob(original, stagePodFrom(original), "w2", []types.ContainerState{{Name: "training", ShouldMigrate: true}}, "", "", "j", "")
	if err == nil || !strings.Contains(err.Error(), KueueQueueLabel) {
		t.Fatalf("want queue label error, got %v", err)
	}
}

func TestCreateMigratedKueueJobOnceReturnsExisting(t *testing.T) {
	clientset := k8sfake.NewSimpleClientset()
	client := NewClientWithClientset(clientset, nil)
	original := originalTrainingJob()
	states := []types.ContainerState{{Name: "training", ShouldMigrate: true}}
	first, err := client.CreateMigratedKueueJobOnce(context.Background(), original, stagePodFrom(original), "w2", states, "", "/output", "keti-migration-abc-output", "rsv-1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := client.CreateMigratedKueueJobOnce(context.Background(), original, stagePodFrom(original), "w2", states, "", "/output", "keti-migration-abc-output", "rsv-1")
	if err != nil || second.Name != first.Name {
		t.Fatalf("second create must return the existing Job: %v %v", second, err)
	}
}

func workloadObj(name, ns, ownerUID string, admitted bool, usage map[string]interface{}, count int64) *unstructured.Unstructured {
	status := map[string]interface{}{}
	if admitted {
		status["conditions"] = []interface{}{map[string]interface{}{"type": "Admitted", "status": "True"}}
		status["admission"] = map[string]interface{}{"clusterQueue": "ai-storage-cluster-queue", "podSetAssignments": []interface{}{
			map[string]interface{}{"name": "main", "count": count, "resourceUsage": usage}}}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kueue.x-k8s.io/v1beta1", "kind": "Workload",
		"metadata": map[string]interface{}{"name": name, "namespace": ns, "ownerReferences": []interface{}{
			map[string]interface{}{"apiVersion": "batch/v1", "kind": "Job", "name": "j", "uid": ownerUID}}},
		"spec":   map[string]interface{}{"podSets": []interface{}{map[string]interface{}{"name": "main", "count": count}}},
		"status": status,
	}}
}

func newWorkloadReader(objs ...runtime.Object) KueueWorkloadReader {
	gvr := schema.GroupVersionResource{Group: "kueue.x-k8s.io", Version: "v1beta1", Resource: "workloads"}
	scheme := runtime.NewScheme()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{gvr: "WorkloadList"}, objs...)
	return KueueWorkloadReader{Dynamic: dyn}
}

func TestKueueWorkloadReaderAdmittedPerPodRequests(t *testing.T) {
	reader := newWorkloadReader(
		workloadObj("job-j-1", "ws", "job-uid-1", true, map[string]interface{}{"cpu": "4", "memory": "2Gi"}, 2),
		workloadObj("job-other", "ws", "other", false, nil, 1),
	)
	wl, err := reader.WorkloadForOwner(context.Background(), "ws", "job-uid-1")
	if err != nil || wl == nil {
		t.Fatalf("wl=%v err=%v", wl, err)
	}
	if !wl.Admitted || wl.ClusterQueue != "ai-storage-cluster-queue" || wl.Name != "job-j-1" {
		t.Fatalf("wl=%+v", wl)
	}
	cpu := wl.PerPodRequests[corev1.ResourceCPU]
	mem := wl.PerPodRequests[corev1.ResourceMemory]
	if cpu.MilliValue() != 2000 || mem.Value() != 1<<30 {
		t.Fatalf("per-pod admitted = cpu %s mem %s, want 2 / 1Gi (resourceUsage / count)", cpu.String(), mem.String())
	}
	none, err := reader.WorkloadForOwner(context.Background(), "ws", "missing")
	if err != nil || none != nil {
		t.Fatalf("unknown owner must return nil, got %v %v", none, err)
	}
	pending, _ := reader.WorkloadForOwner(context.Background(), "ws", "other")
	if pending == nil || pending.Admitted {
		t.Fatalf("not-admitted workload must report Admitted=false: %+v", pending)
	}
}

func TestExceedsAdmitted(t *testing.T) {
	admitted := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("1Gi")}
	ok := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1500m")}
	if why := ExceedsAdmitted(ok, admitted); why != "" {
		t.Fatalf("1.5 cpu within 2 admitted, got %q", why)
	}
	over := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3"), GPUResourceName: resource.MustParse("1")}
	why := ExceedsAdmitted(over, admitted)
	if !strings.Contains(why, "cpu 3 > admitted 2") || !strings.Contains(why, "nvidia.com/gpu 1 > admitted 0") {
		t.Fatalf("why=%q", why)
	}
}

func TestPodTemplateRequestsUsesLimitsWhenRequestsAbsent(t *testing.T) {
	spec := &corev1.PodSpec{Containers: []corev1.Container{
		{Name: "a", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}},
		{Name: "b", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{GPUResourceName: resource.MustParse("1")}}},
	}}
	got := PodSpecRequests(spec)
	cpu, gpu := got[corev1.ResourceCPU], got[GPUResourceName]
	if cpu.MilliValue() != 1000 || gpu.Value() != 1 {
		t.Fatalf("requests=%v", got)
	}
}

// cycle 6 (4.82): the stage pod carried the ORIGINAL Job's kueue.x-k8s.io/workload annotation (Kueue puts it on
// the pods it admits). Copied into the moved Job's template, Kueue tied the new Workload to the finished original
// and declared it finished at once — the Job stayed suspended and no pod was ever created.
func TestBuildMigratedKueueJobDropsKueueAnnotations(t *testing.T) {
	original := originalTrainingJob()
	original.Spec.Template.Annotations = map[string]string{"kueue.x-k8s.io/workload": "job-e2e-r1-train-old", "keti.apollo/stage-id": "training"}
	stage := stagePodFrom(original)
	stage.Annotations["kueue.x-k8s.io/workload"] = "job-e2e-r1-train-old"
	stage.Annotations["kueue.x-k8s.io/podset"] = "main"
	states := []types.ContainerState{{Name: "training", ShouldMigrate: true}}
	job, err := BuildMigratedKueueJob(original, stage, "w2", states, "", "/output", "keti-migration-abc-output", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []map[string]string{job.Annotations, job.Spec.Template.Annotations} {
		for k := range m {
			if strings.HasPrefix(k, "kueue.x-k8s.io/") {
				t.Fatalf("Kueue-owned annotation %s copied into the moved Job: %v", k, m)
			}
		}
	}
	if job.Spec.Template.Annotations["keti.apollo/trace-id"] != "tr-a" {
		t.Fatalf("trace annotation must stay: %v", job.Spec.Template.Annotations)
	}
}

func TestKueueWorkloadReaderReportsFinished(t *testing.T) {
	wl := workloadObj("job-j-1", "ws", "job-uid-1", true, map[string]interface{}{"cpu": "2"}, 1)
	conds := wl.Object["status"].(map[string]interface{})["conditions"].([]interface{})
	wl.Object["status"].(map[string]interface{})["conditions"] = append(conds,
		map[string]interface{}{"type": "Finished", "status": "True", "reason": "JobFinished", "message": "Job finished successfully"})
	got, err := newWorkloadReader(wl).WorkloadForOwner(context.Background(), "ws", "job-uid-1")
	if err != nil || got == nil {
		t.Fatalf("wl=%v err=%v", got, err)
	}
	if !got.Finished || !strings.Contains(got.FinishedMessage, "Job finished successfully") {
		t.Fatalf("Finished condition must be reported: %+v", got)
	}
}

// 4.82 cycle 8: the decode stage mounted the checkpoint at /data, the parent of the workload mount /data/tier-nvme. The
// webhook mirrors the workload mounts read-only into the re-injected io-observer sidecar, and a read-only /data cannot
// hold the /data/tier-nvme mountpoint ("mkdirat ... read-only file system"): the moved pod never started. A stage path
// that overlaps an existing mount (equal, parent or child) uses the dedicated checkpoint path instead.
func TestStageMountAvoidsPathsOverlappingWorkloadMounts(t *testing.T) {
	original := originalTrainingJob() // training mounts /data/tier-nvme
	states := []types.ContainerState{{Name: "training", ShouldMigrate: true}}
	for _, stage := range []string{"/data", "/data/tier-nvme", "/data/tier-nvme/sub", "/data/"} {
		job, err := BuildMigratedKueueJob(original, stagePodFrom(original), "w2", states, "checkpoint-x", stage, "keti-migration-abc-decode", "")
		if err != nil {
			t.Fatal(err)
		}
		var ckpt string
		for _, m := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
			if m.Name == "checkpoint-volume" {
				ckpt = m.MountPath
			}
		}
		if ckpt != "/migration-checkpoint" {
			t.Fatalf("stage %s overlaps /data/tier-nvme: checkpoint mounted at %q, want /migration-checkpoint", stage, ckpt)
		}
	}
	job, _ := BuildMigratedKueueJob(original, stagePodFrom(original), "w2", states, "checkpoint-x", "/output", "keti-migration-abc-output", "")
	for _, m := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.Name == "checkpoint-volume" && m.MountPath != "/output" {
			t.Fatalf("a non-overlapping stage path is kept: got %s", m.MountPath)
		}
	}
	// /database is not under /data
	job, _ = BuildMigratedKueueJob(original, stagePodFrom(original), "w2", states, "checkpoint-x", "/database", "keti-migration-abc-x", "")
	for _, m := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
		if m.Name == "checkpoint-volume" && m.MountPath != "/database" {
			t.Fatalf("/database does not overlap /data/tier-nvme: got %s", m.MountPath)
		}
	}
}
