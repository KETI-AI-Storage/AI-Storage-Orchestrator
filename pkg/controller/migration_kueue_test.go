// v2.13 item 8: soft reservation (2PC) + Kueue A — the moved training of a Kueue-admitted Job is a
// Kueue Job admitted inside the same quota; capacity on the destination is held from PREPARE to
// RELEASE; every failure path releases the reservation and removes the moved Job.
package controller

import (
	"bytes"
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/reservation"
	"ai-storage-orchestrator/pkg/types"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func captureControllerLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

const kTrace = "tr-kueue-a"

func kNode(name, cpu string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{
		Allocatable: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse("16Gi")},
		Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
}

func kOriginal(cpu string) (*batchv1.Job, *corev1.Pod) {
	backoff := int32(0)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e-r1-train", Namespace: "ws", UID: "orig-job-uid",
			Labels: map[string]string{k8s.KueueQueueLabel: "ai-storage-queue"}, Annotations: map[string]string{"keti.apollo/trace-id": kTrace}},
		Spec: batchv1.JobSpec{BackoffLimit: &backoff, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app.kubernetes.io/name": "pipeline"}},
			Spec: corev1.PodSpec{RestartPolicy: corev1.RestartPolicyNever, Containers: []corev1.Container{{Name: "training", Image: "train:1",
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}}}}}}},
	}
	controllerTrue := true
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "e2e-r1-train-abc", Namespace: "ws", UID: "orig-pod-uid",
			Annotations:     map[string]string{"keti.apollo/trace-id": kTrace},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID, Controller: &controllerTrue}}},
		Spec: corev1.PodSpec{NodeName: "w1", Containers: []corev1.Container{
			{Name: "training", Image: "train:1", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu)}}},
			// webhook-injected sidecar: part of the moved pod's real requests, not of the Kueue template
			{Name: "insight-trace", Image: "it:1", Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")}}},
		}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{
			{Name: "training", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			{Name: "insight-trace", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		}},
	}
	return job, pod
}

func kWorkload(name, ownerName string, ownerUID k8stypes.UID, admitted bool, cpu string) *unstructured.Unstructured {
	status := map[string]interface{}{}
	if admitted {
		status["conditions"] = []interface{}{map[string]interface{}{"type": "Admitted", "status": "True"}}
		status["admission"] = map[string]interface{}{"clusterQueue": "ai-storage-cluster-queue", "podSetAssignments": []interface{}{
			map[string]interface{}{"name": "main", "count": int64(1), "resourceUsage": map[string]interface{}{"cpu": cpu}}}}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kueue.x-k8s.io/v1beta1", "kind": "Workload",
		"metadata": map[string]interface{}{"name": name, "namespace": "ws", "ownerReferences": []interface{}{
			map[string]interface{}{"apiVersion": "batch/v1", "kind": "Job", "name": ownerName, "uid": string(ownerUID)}}},
		"spec": map[string]interface{}{"podSets": []interface{}{map[string]interface{}{"name": "main", "count": int64(1)}}}, "status": status,
	}}
}

type kueueEnv struct {
	clientset *fake.Clientset
	dyn       *dynamicfake.FakeDynamicClient
	mc        *MigrationController
	store     *reservation.MemoryStore
}

func newKueueEnv(t *testing.T, targetCPU, podCPU, admittedCPU string) *kueueEnv {
	t.Helper()
	job, pod := kOriginal(podCPU)
	clientset := fake.NewSimpleClientset(kNode("w1", "8"), kNode("w2", targetCPU), job, pod)
	gvr := schema.GroupVersionResource{Group: "kueue.x-k8s.io", Version: "v1beta1", Resource: "workloads"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "WorkloadList"},
		kWorkload("job-e2e-r1-train-1", job.Name, job.UID, true, admittedCPU))
	mc := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	mc.postMetricWait = 0
	mc.kueuePollInterval = 5 * time.Millisecond
	store := reservation.NewMemoryStore()
	mc.SetReservationManager(&reservation.Manager{Store: store, Client: clientset})
	mc.SetKueueWorkloads(k8s.KueueWorkloadReader{Dynamic: dyn})
	return &kueueEnv{clientset: clientset, dyn: dyn, mc: mc, store: store}
}

// simulateKueue plays Kueue + kubelet: once the moved Job exists, its Workload is admitted and its pod
// runs (here already Succeeded so the output stage completes without exec) on the node of its affinity.
func (e *kueueEnv) simulateKueue(t *testing.T, admit bool, stop <-chan struct{}) {
	gvr := schema.GroupVersionResource{Group: "kueue.x-k8s.io", Version: "v1beta1", Resource: "workloads"}
	go func() {
		done := map[string]bool{}
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			jobs, err := e.clientset.BatchV1().Jobs("ws").List(context.Background(), metav1.ListOptions{LabelSelector: "migration.ai-storage/job=true"})
			if err != nil {
				continue
			}
			for i := range jobs.Items {
				j := &jobs.Items[i]
				if done[j.Name] || !admit {
					continue
				}
				done[j.Name] = true
				_, _ = e.dyn.Resource(gvr).Namespace("ws").Create(context.Background(), kWorkload("job-"+j.Name, j.Name, j.UID, true, "1"), metav1.CreateOptions{})
				node := j.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchFields[0].Values[0]
				controllerTrue := true
				labels := map[string]string{"job-name": j.Name}
				for k, v := range j.Spec.Template.Labels {
					labels[k] = v
				}
				spec := *j.Spec.Template.Spec.DeepCopy()
				spec.NodeName = node
				_, _ = e.clientset.CoreV1().Pods("ws").Create(context.Background(), &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: j.Name + "-x1", Namespace: "ws", Labels: labels, Annotations: j.Spec.Template.Annotations,
						OwnerReferences: []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: j.Name, UID: j.UID, Controller: &controllerTrue}}},
					Spec:   spec,
					Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
				}, metav1.CreateOptions{})
			}
		}
	}()
}

func (e *kueueEnv) start(t *testing.T) string {
	t.Helper()
	req := &types.MigrationRequest{PodName: "e2e-r1-train-abc", PodNamespace: "ws", TargetNode: "w2", Stage: stageOutput, Timeout: 30}
	resp, err := e.mc.StartMigrationForAction(req, &types.ActionPlanV1{TraceID: kTrace, ActionID: "act-1", IdempotencyKey: "idem-1"})
	if err != nil {
		t.Fatal(err)
	}
	return resp.MigrationID
}

func waitTerminal(t *testing.T, mc *MigrationController, id string, timeout time.Duration) *types.MigrationResponse {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		r, err := mc.GetMigrationStatus(id)
		if err == nil && migrationStatusIsTerminal(r.Status) {
			return r
		}
		time.Sleep(5 * time.Millisecond)
	}
	r, err := mc.GetMigrationStatus(id)
	t.Fatalf("migration %s not terminal: %#v %v", id, r, err)
	return nil
}

func TestKueueAMovedTrainingIsAKueueJobAndReservationCommitsThenReleases(t *testing.T) {
	buf := captureControllerLog(t)
	env := newKueueEnv(t, "8", "1", "1")
	stop := make(chan struct{})
	defer close(stop)
	env.simulateKueue(t, true, stop)
	id := env.start(t)
	resp := waitTerminal(t, env.mc, id, 5*time.Second)
	if resp.Status != types.MigrationStatusCompleted {
		t.Fatalf("status=%s message=%s\n%s", resp.Status, resp.Message, buf.String())
	}
	if resp.Details.KueueJobName == "" || resp.Details.ReservationID == "" || resp.Details.ReservedNode != "w2" {
		t.Fatalf("details=%+v", resp.Details)
	}
	moved, err := env.clientset.BatchV1().Jobs("ws").Get(context.Background(), resp.Details.KueueJobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("moved Kueue Job missing: %v", err)
	}
	if moved.Labels[k8s.KueueQueueLabel] != "ai-storage-queue" || moved.Spec.Suspend == nil || !*moved.Spec.Suspend {
		t.Fatalf("moved Job must carry the original queue label and be created suspended: %+v", moved.ObjectMeta)
	}
	if moved.Spec.Template.Labels["migration.ai-storage/job"] != "true" || moved.Spec.Template.Annotations["keti.apollo/trace-id"] != kTrace {
		t.Fatalf("e2e/P6 evidence labels missing on the moved pod template")
	}
	if _, err := env.clientset.BatchV1().Jobs("ws").Get(context.Background(), "e2e-r1-train", metav1.GetOptions{}); err == nil {
		t.Fatalf("original Job must be deleted after the moved Job is admitted and Running")
	}
	r, _ := env.store.Get(context.Background(), resp.Details.ReservationID)
	if r.State != reservation.StateReleased {
		t.Fatalf("reservation state=%s want released", r.State)
	}
	if r.Resources.CPUMilli != 1100 {
		t.Fatalf("reservation cpu=%dm want 1100m (moved pod's real requests incl. sidecar)", r.Resources.CPUMilli)
	}
	out := buf.String()
	prep := strings.Index(out, "trace_id="+kTrace+" [2PC] prepare id=")
	created := strings.Index(out, "trace_id="+kTrace+" [KueueA] moved Job created")
	commit := strings.Index(out, "trace_id="+kTrace+" [2PC] commit id=")
	deleted := strings.Index(out, "deleted owning Job e2e-r1-train")
	release := strings.Index(out, "trace_id="+kTrace+" [2PC] release id=")
	if prep < 0 || created < 0 || commit < 0 || deleted < 0 || release < 0 || !(prep < created && created < commit && commit < deleted && deleted < release) {
		t.Fatalf("order prepare(%d) < create(%d) < commit(%d) < delete original(%d) < release(%d) violated:\n%s", prep, created, commit, deleted, release, out)
	}
	if !strings.Contains(out, "[KueueA] moved Job admitted workload=job-"+resp.Details.KueueJobName+" cluster_queue=ai-storage-cluster-queue") {
		t.Fatalf("missing admission line:\n%s", out)
	}
}

func TestKueueARefusesWhenMovedPodNeedsMoreThanAdmitted(t *testing.T) {
	buf := captureControllerLog(t)
	env := newKueueEnv(t, "8", "2", "1")
	id := env.start(t)
	resp := waitTerminal(t, env.mc, id, 5*time.Second)
	if resp.Status != types.MigrationStatusFailed || !strings.Contains(resp.Message, "cpu 2 > admitted 1") {
		t.Fatalf("want refusal with reason, got %s %q", resp.Status, resp.Message)
	}
	jobs, _ := env.clientset.BatchV1().Jobs("ws").List(context.Background(), metav1.ListOptions{LabelSelector: "migration.ai-storage/job=true"})
	if len(jobs.Items) != 0 {
		t.Fatalf("no moved Job may be created when the move exceeds the admitted quota")
	}
	if all, _ := env.store.List(context.Background()); len(all) != 0 {
		t.Fatalf("no reservation may be prepared when the move is refused: %v", all)
	}
	if _, err := env.clientset.BatchV1().Jobs("ws").Get(context.Background(), "e2e-r1-train", metav1.GetOptions{}); err != nil {
		t.Fatalf("original Job must stay: %v (%s)", err, buf.String())
	}
}

func TestReservationRefusedFailsBeforeAnythingOnDestination(t *testing.T) {
	env := newKueueEnv(t, "1", "1", "1") // w2 has 1 core; the moved pod needs 1.1 (training + sidecar)
	id := env.start(t)
	resp := waitTerminal(t, env.mc, id, 5*time.Second)
	if resp.Status != types.MigrationStatusFailed || !strings.Contains(resp.Message, "soft reservation refused") {
		t.Fatalf("want reservation refusal, got %s %q", resp.Status, resp.Message)
	}
	jobs, _ := env.clientset.BatchV1().Jobs("ws").List(context.Background(), metav1.ListOptions{LabelSelector: "migration.ai-storage/job=true"})
	pods, _ := env.clientset.CoreV1().Pods("ws").List(context.Background(), metav1.ListOptions{LabelSelector: "migration.ai-storage/job=true"})
	if len(jobs.Items)+len(pods.Items) != 0 {
		t.Fatalf("nothing may be created on the destination after a refused PREPARE")
	}
}

func TestKueueANotAdmittedReleasesReservationAndDeletesMovedJob(t *testing.T) {
	buf := captureControllerLog(t)
	env := newKueueEnv(t, "8", "1", "1")
	env.mc.kueueAdmissionTimeout = 100 * time.Millisecond
	id := env.start(t)
	resp := waitTerminal(t, env.mc, id, 5*time.Second)
	if resp.Status != types.MigrationStatusFailed || !strings.Contains(resp.Message, "not admitted by Kueue") {
		t.Fatalf("want admission timeout failure, got %s %q", resp.Status, resp.Message)
	}
	all, _ := env.store.List(context.Background())
	if len(all) != 1 || all[0].State != reservation.StateReleased {
		t.Fatalf("reservation must be released on failure: %+v", all)
	}
	jobs, _ := env.clientset.BatchV1().Jobs("ws").List(context.Background(), metav1.ListOptions{LabelSelector: "migration.ai-storage/job=true"})
	if len(jobs.Items) != 0 {
		t.Fatalf("a never-admitted moved Job must be deleted (it would run later as a duplicate)")
	}
	if _, err := env.clientset.BatchV1().Jobs("ws").Get(context.Background(), "e2e-r1-train", metav1.GetOptions{}); err != nil {
		t.Fatalf("original Job must stay when the move fails: %v", err)
	}
	if !strings.Contains(buf.String(), "trace_id="+kTrace+" [2PC] release id=") {
		t.Fatalf("missing [2PC] release line:\n%s", buf.String())
	}
}

func TestBarePodMoveCarriesReservationLabel(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "bare", Namespace: "ws", UID: "bare-uid"},
		Spec: corev1.PodSpec{NodeName: "w1", Containers: []corev1.Container{{Name: "c", Image: "x",
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: "c", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	clientset := fake.NewSimpleClientset(kNode("w1", "8"), kNode("w2", "8"), pod)
	mc := NewMigrationController(k8s.NewClientWithClientset(clientset, nil), nil, NewStageExecutionPlanStore())
	mc.postMetricWait = 0
	store := reservation.NewMemoryStore()
	mc.SetReservationManager(&reservation.Manager{Store: store, Client: clientset})
	// kubelet: the pinned optimized pod finishes at once (the output stage then completes without exec)
	clientset.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if p, ok := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod); ok && p.Labels["migration.ai-storage/job"] == "true" {
			p.Status.Phase = corev1.PodSucceeded
		}
		return false, nil, nil
	})
	resp, err := mc.StartMigration(&types.MigrationRequest{PodName: "bare", PodNamespace: "ws", TargetNode: "w2", Stage: stageOutput, Timeout: 30})
	if err != nil {
		t.Fatal(err)
	}
	final := waitTerminal(t, mc, resp.MigrationID, 5*time.Second)
	if final.Status != types.MigrationStatusCompleted {
		t.Fatalf("status=%s %s", final.Status, final.Message)
	}
	moved, err := clientset.CoreV1().Pods("ws").Get(context.Background(), final.Details.NewPodName, metav1.GetOptions{})
	if err != nil || moved.Labels[reservation.PodLabel] != final.Details.ReservationID {
		t.Fatalf("bare moved pod must carry the reservation owner label: %v %v", moved, err)
	}
	r, _ := store.Get(context.Background(), final.Details.ReservationID)
	if r.State != reservation.StateReleased {
		t.Fatalf("state=%s", r.State)
	}
}

// A moved Job whose Workload is already Finished never gets a pod (Kueue will not resume it). The move must fail
// at once with that reason instead of waiting out the admission timeout (cycle 6 waited 1m40s on "admitted").
func TestKueueAFinishedWorkloadFailsFastWithReason(t *testing.T) {
	env := newKueueEnv(t, "8", "1", "1")
	env.mc.kueueAdmissionTimeout = 20 * time.Second
	gvr := schema.GroupVersionResource{Group: "kueue.x-k8s.io", Version: "v1beta1", Resource: "workloads"}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			jobs, _ := env.clientset.BatchV1().Jobs("ws").List(context.Background(), metav1.ListOptions{LabelSelector: "migration.ai-storage/job=true"})
			for i := range jobs.Items {
				j := &jobs.Items[i]
				wl := kWorkload("job-"+j.Name, j.Name, j.UID, true, "1")
				st := wl.Object["status"].(map[string]interface{})
				st["conditions"] = append(st["conditions"].([]interface{}),
					map[string]interface{}{"type": "Finished", "status": "True", "reason": "JobFinished", "message": "Job finished successfully"})
				_, _ = env.dyn.Resource(gvr).Namespace("ws").Create(context.Background(), wl, metav1.CreateOptions{})
			}
		}
	}()
	start := time.Now()
	id := env.start(t)
	resp := waitTerminal(t, env.mc, id, 10*time.Second)
	if resp.Status != types.MigrationStatusFailed || !strings.Contains(resp.Message, "finished") {
		t.Fatalf("want a 'Workload finished' failure, got %s %q", resp.Status, resp.Message)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("a finished Workload must fail fast, took %s", time.Since(start))
	}
	jobs, _ := env.clientset.BatchV1().Jobs("ws").List(context.Background(), metav1.ListOptions{LabelSelector: "migration.ai-storage/job=true"})
	if len(jobs.Items) != 0 {
		t.Fatalf("moved Job must be deleted after the failure")
	}
}
