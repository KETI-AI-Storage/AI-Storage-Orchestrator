// kueue_job.go — v2.13 "Kueue A": a migrated Kueue-admitted training is re-created as a Kueue Job
// (same template as the original Job, completed containers excluded, queue label kept, destination
// fixed by a required node affinity, suspended so Kueue admits it within the same quota) instead of
// an owner-less bare pod that Kueue cannot see.
package k8s

import (
	"context"
	"fmt"
	"sort"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"

	"ai-storage-orchestrator/pkg/types"
)

const (
	// KueueQueueLabel is the Kueue LocalQueue label on Jobs.
	KueueQueueLabel = "kueue.x-k8s.io/queue-name"
	// KueuePriorityClassLabel is kept on the moved Job so it keeps the original's Kueue priority.
	KueuePriorityClassLabel = "kueue.x-k8s.io/priority-class"
	// ReservationPodLabel is the soft-reservation owner label (same key as reservation.PodLabel).
	ReservationPodLabel = "keti.apollo/reservation-id"
	// MigrationSchedulerName is the scheduler the moved pod keeps.
	MigrationSchedulerName = "ai-storage-scheduler"
	// GPUResourceName is the GPU extended resource.
	GPUResourceName corev1.ResourceName = "nvidia.com/gpu"
)

// KueueWorkloadGVR is the Kueue Workload resource (same version the P1 enricher reads).
var KueueWorkloadGVR = schema.GroupVersionResource{Group: "kueue.x-k8s.io", Version: "v1beta1", Resource: "workloads"}

// IsKueueJob reports whether a Job is queued through Kueue.
func IsKueueJob(job *batchv1.Job) bool {
	return job != nil && strings.TrimSpace(job.Labels[KueueQueueLabel]) != ""
}

// reservedJobLabel reports labels set by the Job controller or Kueue that must not be copied.
func reservedJobLabel(key string) bool {
	switch key {
	case "controller-uid", "job-name", KueueQueueLabel, KueuePriorityClassLabel:
		return true
	}
	return strings.HasPrefix(key, "batch.kubernetes.io/") || strings.HasPrefix(key, "kueue.x-k8s.io/")
}

// trackedAnnotation reports the trace/migration annotations copied onto the moved Job object.
func trackedAnnotation(key string) bool {
	if kueueOwnedAnnotation(key) {
		return false
	}
	return strings.HasPrefix(key, "keti.apollo/") || strings.HasPrefix(key, "migration.ai-storage/") || strings.HasPrefix(key, "ai-storage.keti/")
}

// kueueOwnedAnnotation reports annotations Kueue writes on the pods/templates it admits (for example
// kueue.x-k8s.io/workload = the ORIGINAL Workload). Copied into the moved Job they tie the new Workload to the
// original one, which Kueue then declares finished: the Job stays suspended and never gets a pod (4.82 cycle 6).
func kueueOwnedAnnotation(key string) bool {
	return strings.HasPrefix(key, "kueue.x-k8s.io/")
}

// BuildMigratedKueueJob builds the moved training Job. Containers and volumes follow
// buildOptimizedPodSpec (only ShouldMigrate containers, checkpoint/stage mount) applied to the
// ORIGINAL Job's pod template — so webhook-injected sidecars are re-injected on pod creation rather
// than copied, and the Kueue Workload is computed from the same template the original was admitted
// with. The stage pod supplies the trace/migration annotations.
func BuildMigratedKueueJob(original *batchv1.Job, stagePod *corev1.Pod, targetNode string, containerStates []types.ContainerState, checkpointPVC, stageMountPath, name, reservationID string) (*batchv1.Job, error) {
	if original == nil || stagePod == nil {
		return nil, fmt.Errorf("original Job and stage pod are required")
	}
	queue := strings.TrimSpace(original.Labels[KueueQueueLabel])
	if queue == "" {
		return nil, fmt.Errorf("original Job %s/%s has no %s label", original.Namespace, original.Name, KueueQueueLabel)
	}
	if strings.TrimSpace(targetNode) == "" || strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("target node and Job name are required")
	}
	synthetic := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: stagePod.Name, Namespace: original.Namespace, Annotations: stagePod.Annotations},
		Spec:       *original.Spec.Template.Spec.DeepCopy(),
	}
	built := buildOptimizedPodSpec(synthetic, targetNode, containerStates, checkpointPVC, stageMountPath)
	if len(built.Spec.Containers) == 0 {
		return nil, fmt.Errorf("no container of the original Job template is to be migrated")
	}
	spec := built.Spec
	spec.NodeName = ""
	spec.SchedulerName = MigrationSchedulerName
	if spec.Affinity == nil {
		spec.Affinity = &corev1.Affinity{}
	}
	spec.Affinity.NodeAffinity = &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{
			Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{targetNode},
		}}}},
	}}

	tplLabels := map[string]string{}
	for k, v := range original.Spec.Template.Labels {
		if !reservedJobLabel(k) {
			tplLabels[k] = v
		}
	}
	for k, v := range built.Labels {
		tplLabels[k] = v
	}
	if reservationID != "" {
		tplLabels[ReservationPodLabel] = reservationID
	}
	tplAnnotations := map[string]string{}
	for k, v := range built.Annotations {
		if !kueueOwnedAnnotation(k) {
			tplAnnotations[k] = v
		}
	}

	jobLabels := map[string]string{}
	for k, v := range original.Labels {
		if !reservedJobLabel(k) {
			jobLabels[k] = v
		}
	}
	jobLabels[KueueQueueLabel] = queue
	if pc := original.Labels[KueuePriorityClassLabel]; pc != "" {
		jobLabels[KueuePriorityClassLabel] = pc
	}
	jobLabels["migration.ai-storage/job"] = "true"
	jobLabels["migration.ai-storage/original-job"] = original.Name
	jobLabels["migration.ai-storage/target-node"] = targetNode
	if reservationID != "" {
		jobLabels[ReservationPodLabel] = reservationID
	}
	jobAnnotations := map[string]string{}
	for k, v := range original.Annotations {
		if trackedAnnotation(k) {
			jobAnnotations[k] = v
		}
	}
	for k, v := range tplAnnotations {
		if trackedAnnotation(k) {
			jobAnnotations[k] = v
		}
	}

	suspend := true
	one := int32(1)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: original.Namespace, Labels: jobLabels, Annotations: jobAnnotations},
		Spec: batchv1.JobSpec{
			Suspend:     &suspend,
			Parallelism: &one,
			Completions: &one,
			Template:    corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: tplLabels, Annotations: tplAnnotations}, Spec: spec},
		},
	}
	if original.Spec.BackoffLimit != nil {
		b := *original.Spec.BackoffLimit
		job.Spec.BackoffLimit = &b
	}
	return job, nil
}

// CreateMigratedKueueJobOnce creates the moved Job with a deterministic name, or returns the existing one.
func (c *Client) CreateMigratedKueueJobOnce(ctx context.Context, original *batchv1.Job, stagePod *corev1.Pod, targetNode string, containerStates []types.ContainerState, checkpointPVC, stageMountPath, name, reservationID string) (*batchv1.Job, error) {
	if c == nil || c.clientset == nil {
		return nil, fmt.Errorf("Kubernetes client is not configured")
	}
	job, err := BuildMigratedKueueJob(original, stagePod, targetNode, containerStates, checkpointPVC, stageMountPath, name, reservationID)
	if err != nil {
		return nil, err
	}
	created, err := c.clientset.BatchV1().Jobs(job.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return c.clientset.BatchV1().Jobs(job.Namespace).Get(ctx, name, metav1.GetOptions{})
	}
	return created, err
}

// PodSpecRequests sums effective per-pod requests (requests, else limits), max'ed with init
// containers, plus overhead — the same per-pod total Kueue accounts for a pod template.
func PodSpecRequests(spec *corev1.PodSpec) corev1.ResourceList {
	out := corev1.ResourceList{}
	if spec == nil {
		return out
	}
	effective := func(c *corev1.Container) corev1.ResourceList {
		r := corev1.ResourceList{}
		for n, q := range c.Resources.Limits {
			r[n] = q.DeepCopy()
		}
		for n, q := range c.Resources.Requests {
			r[n] = q.DeepCopy()
		}
		return r
	}
	for i := range spec.Containers {
		for n, q := range effective(&spec.Containers[i]) {
			cur := out[n]
			cur.Add(q)
			out[n] = cur
		}
	}
	for i := range spec.InitContainers {
		for n, q := range effective(&spec.InitContainers[i]) {
			if cur, ok := out[n]; !ok || q.Cmp(cur) > 0 {
				out[n] = q.DeepCopy()
			}
		}
	}
	for n, q := range spec.Overhead {
		cur := out[n]
		cur.Add(q)
		out[n] = cur
	}
	return out
}

// ExceedsAdmitted returns a reason when any requested resource is larger than the admitted per-pod
// amount ("" when the moved pod stays inside what Kueue admitted).
func ExceedsAdmitted(requested, admitted corev1.ResourceList) string {
	names := make([]string, 0, len(requested))
	for n := range requested {
		names = append(names, string(n))
	}
	sort.Strings(names)
	var parts []string
	for _, n := range names {
		q := requested[corev1.ResourceName(n)]
		if q.IsZero() {
			continue
		}
		a, ok := admitted[corev1.ResourceName(n)]
		if !ok {
			a = resource.Quantity{}
		}
		if q.Cmp(a) > 0 {
			parts = append(parts, fmt.Sprintf("%s %s > admitted %s", n, q.String(), a.String()))
		}
	}
	return strings.Join(parts, ", ")
}

// KueueWorkload is the part of a Kueue Workload the migration needs.
type KueueWorkload struct {
	Name         string
	Admitted     bool
	ClusterQueue string
	// Finished is the Workload's Finished=True condition (Kueue will not start its Job any more).
	Finished        bool
	FinishedMessage string
	// PerPodRequests is the admitted resource usage of the (single) pod set divided by its count.
	PerPodRequests corev1.ResourceList
}

// KueueWorkloadReader reads Kueue Workloads with the dynamic client.
type KueueWorkloadReader struct {
	Dynamic dynamic.Interface
}

// WorkloadForOwner returns the Workload whose ownerReferences include ownerUID (nil when none).
func (r KueueWorkloadReader) WorkloadForOwner(ctx context.Context, namespace string, ownerUID k8stypes.UID) (*KueueWorkload, error) {
	if r.Dynamic == nil {
		return nil, fmt.Errorf("Kueue Workload reader is not configured (no dynamic client)")
	}
	list, err := r.Dynamic.Resource(KueueWorkloadGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list Kueue Workloads: %w", err)
	}
	for i := range list.Items {
		wl := &list.Items[i]
		owned := false
		for _, o := range wl.GetOwnerReferences() {
			if o.UID == ownerUID {
				owned = true
			}
		}
		if !owned {
			continue
		}
		return parseWorkload(wl)
	}
	return nil, nil
}

func parseWorkload(wl *unstructured.Unstructured) (*KueueWorkload, error) {
	out := &KueueWorkload{Name: wl.GetName(), PerPodRequests: corev1.ResourceList{}}
	conds, _, _ := unstructured.NestedSlice(wl.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]interface{})
		if m["type"] == "Admitted" && m["status"] == "True" {
			out.Admitted = true
		}
		if m["type"] == "Finished" && m["status"] == "True" {
			out.Finished = true
			out.FinishedMessage = strings.TrimSpace(fmt.Sprintf("%v: %v", m["reason"], m["message"]))
		}
	}
	out.ClusterQueue, _, _ = unstructured.NestedString(wl.Object, "status", "admission", "clusterQueue")
	if !out.Admitted {
		return out, nil
	}
	assignments, _, _ := unstructured.NestedSlice(wl.Object, "status", "admission", "podSetAssignments")
	if len(assignments) != 1 {
		return nil, fmt.Errorf("Workload %s has %d pod set assignments; only single-pod-set training Jobs are migrated", wl.GetName(), len(assignments))
	}
	a, _ := assignments[0].(map[string]interface{})
	count := int64(0)
	switch v := a["count"].(type) {
	case int64:
		count = v
	case float64:
		count = int64(v)
	}
	if count <= 0 {
		if sets, _, _ := unstructured.NestedSlice(wl.Object, "spec", "podSets"); len(sets) == 1 {
			if m, ok := sets[0].(map[string]interface{}); ok {
				switch v := m["count"].(type) {
				case int64:
					count = v
				case float64:
					count = int64(v)
				}
			}
		}
	}
	if count <= 0 {
		return nil, fmt.Errorf("Workload %s admitted pod count is unknown", wl.GetName())
	}
	usage, _ := a["resourceUsage"].(map[string]interface{})
	for name, raw := range usage {
		s, ok := raw.(string)
		if !ok {
			continue
		}
		q, err := resource.ParseQuantity(s)
		if err != nil {
			return nil, fmt.Errorf("Workload %s resourceUsage %s=%q: %w", wl.GetName(), name, s, err)
		}
		out.PerPodRequests[corev1.ResourceName(name)] = *resource.NewMilliQuantity(q.MilliValue()/count, q.Format)
	}
	return out, nil
}
