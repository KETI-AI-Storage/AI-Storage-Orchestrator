// migration_reservation.go — v2.13 item 8: Soft-Reserve + Two-Phase Commit and "Kueue A".
//
// PREPARE (before anything exists on the destination): the moved pod's real requests are held on
// the planned node, or on another node of the same rack, minus other workloads' active reservations.
// COMMIT: once the moved workload is admitted (Kueue) and its pod runs on the reserved node.
// RELEASE: after the original is deleted (move complete) and on every failure/timeout path.
// EXPIRE: by TTL (reservation.Manager.GC).
//
// Kueue A: a pod owned by a Kueue-queued Job moves as a new Kueue Job (same template, completed
// containers excluded, same queue label, required node affinity to the reserved node, suspended so
// Kueue admits it) instead of an owner-less bare pod. The move is refused when the moved template
// would request more than the original Workload was admitted with. Order: moved Job admitted +
// Running → COMMIT → original Job deleted → RELEASE (today's create-then-delete order is kept, so
// both Workloads are admitted for the overlap and Kueue sees both — no hidden double booking).
package controller

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"ai-storage-orchestrator/pkg/k8s"
	"ai-storage-orchestrator/pkg/reservation"
	"ai-storage-orchestrator/pkg/types"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

// ReservationManager is the 2PC surface the migration uses (reservation.Manager in production).
type ReservationManager interface {
	Prepare(ctx context.Context, req reservation.PrepareRequest) (*reservation.Reservation, error)
	Commit(ctx context.Context, id, reason string) (*reservation.Reservation, error)
	Release(ctx context.Context, id, reason string) (*reservation.Reservation, error)
}

// KueueWorkloads reads the Kueue Workload owned by a Job (k8s.KueueWorkloadReader in production).
type KueueWorkloads interface {
	WorkloadForOwner(ctx context.Context, namespace string, ownerUID k8stypes.UID) (*k8s.KueueWorkload, error)
}

// SetReservationManager enables the soft reservation. nil keeps the pre-v2.13 behaviour.
func (mc *MigrationController) SetReservationManager(m ReservationManager) {
	if mc != nil {
		mc.reservations = m
	}
}

// SetKueueWorkloads wires the Kueue Workload reader required by Kueue A.
func (mc *MigrationController) SetKueueWorkloads(k KueueWorkloads) {
	if mc != nil {
		mc.kueueWorkloads = k
	}
}

func (mc *MigrationController) jobTraceID(job *MigrationJob, pod *corev1.Pod) string {
	mc.migrationsMux.RLock()
	trace := job.TraceID
	if trace == "" && job.Request != nil {
		trace = job.Request.PolicyAnnotations["keti.apollo/trace-id"]
	}
	mc.migrationsMux.RUnlock()
	if trace == "" && pod != nil {
		trace = pod.Annotations["keti.apollo/trace-id"]
	}
	return trace
}

func logTraceTag(trace, tag, format string, args ...interface{}) {
	log.Printf("trace_id=%s [%s] "+format, append([]interface{}{trace, tag}, args...)...)
}

// originalKueueJob returns the owning Job when it is queued through Kueue (nil for bare pods,
// non-Kueue Jobs, or once the original Job is gone).
func (mc *MigrationController) originalKueueJob(ctx context.Context, job *MigrationJob) (*batchv1.Job, error) {
	if job == nil || !k8s.IsMigratableController(job.OwnerRef) || mc.k8sClient == nil || mc.k8sClient.Clientset() == nil {
		return nil, nil
	}
	original, err := mc.k8sClient.Clientset().BatchV1().Jobs(job.Request.PodNamespace).Get(ctx, job.OwnerRef.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read owning Job %s: %w", job.OwnerRef.Name, err)
	}
	if job.OwnerRef.UID != "" && original.UID != job.OwnerRef.UID {
		return nil, fmt.Errorf("owning Job UID changed: expected=%s actual=%s", job.OwnerRef.UID, original.UID)
	}
	if !k8s.IsKueueJob(original) {
		return nil, nil
	}
	return original, nil
}

func shouldMigrateNames(job *MigrationJob) map[string]bool {
	names := map[string]bool{}
	if job.Details == nil {
		return names
	}
	for _, s := range job.Details.ContainerStates {
		if s.ShouldMigrate {
			names[s.Name] = true
		}
	}
	return names
}

// checkInsideKueueAdmission refuses a Kueue-A move whose template would request more than the
// original Workload was admitted with ("stays inside what Kueue admitted").
func (mc *MigrationController) checkInsideKueueAdmission(ctx context.Context, job *MigrationJob, original *batchv1.Job, trace string) error {
	if mc.kueueWorkloads == nil {
		return fmt.Errorf("Kueue A: Kueue Workload reader is not configured; refusing to move a Kueue-admitted Job outside Kueue")
	}
	wl, err := mc.kueueWorkloads.WorkloadForOwner(ctx, original.Namespace, original.UID)
	if err != nil {
		return fmt.Errorf("Kueue A: %w", err)
	}
	if wl == nil || !wl.Admitted {
		return fmt.Errorf("Kueue A: original Job %s has no admitted Kueue Workload", original.Name)
	}
	keep := shouldMigrateNames(job)
	tpl := original.Spec.Template.Spec.DeepCopy()
	var containers []corev1.Container
	for _, c := range tpl.Containers {
		if keep[c.Name] {
			containers = append(containers, c)
		}
	}
	tpl.Containers = containers
	requested := k8s.PodSpecRequests(tpl)
	if why := k8s.ExceedsAdmitted(requested, wl.PerPodRequests); why != "" {
		logTraceTag(trace, "KueueA", "move refused: moved Job would exceed the admitted Workload %s (%s)", wl.Name, why)
		return fmt.Errorf("Kueue A: moved Job would request more than the original admitted Workload %s: %s", wl.Name, why)
	}
	logTraceTag(trace, "KueueA", "move stays inside admitted Workload %s cluster_queue=%s requested=%s admitted_per_pod=%s", wl.Name, wl.ClusterQueue, formatResourceList(requested), formatResourceList(wl.PerPodRequests))
	return nil
}

// prepareMigration runs the Kueue A budget check and the 2PC PREPARE. It is called after the
// container states are captured and before anything is created on the destination.
func (mc *MigrationController) prepareMigration(job *MigrationJob) error {
	ctx := job.ctx
	mc.migrationsMux.RLock()
	existing := ""
	if job.Details != nil {
		existing = job.Details.ReservationID
	}
	mc.migrationsMux.RUnlock()
	if existing != "" { // recovered job: keep its reservation (COMMIT reports it honestly if it expired)
		return nil
	}
	pod, err := mc.k8sClient.GetPod(ctx, job.Request.PodNamespace, job.Request.PodName)
	if err != nil {
		return fmt.Errorf("get original pod: %w", err)
	}
	trace := mc.jobTraceID(job, pod)
	original, err := mc.originalKueueJob(ctx, job)
	if err != nil {
		return err
	}
	if original != nil {
		if err := mc.checkInsideKueueAdmission(ctx, job, original, trace); err != nil {
			return err
		}
	}
	if mc.reservations == nil {
		return nil
	}
	keep := shouldMigrateNames(job)
	workload := job.Request.PodName
	if job.OwnerRef != nil {
		workload = job.OwnerRef.Name
	}
	r, err := mc.reservations.Prepare(ctx, reservation.PrepareRequest{
		TraceID: trace, Namespace: job.Request.PodNamespace, Workload: workload, MigrationID: job.ID,
		PlannedNode: job.Request.TargetNode, SourceNode: job.Request.SourceNode,
		Resources: reservation.ResourcesFromPodSpec(&pod.Spec, func(name string) bool { return keep[name] }),
		TTL:       migrationTimeout(job.Request),
	})
	if err != nil {
		return fmt.Errorf("soft reservation refused: %w", err)
	}
	mc.migrationsMux.Lock()
	job.Details.ReservationID = r.ID
	job.Details.ReservedNode = r.Node
	planned := job.Request.TargetNode
	if r.Node != planned {
		job.Request.TargetNode = r.Node
	}
	mc.migrationsMux.Unlock()
	if r.Node != planned {
		logTraceTag(trace, "2PC", "destination changed by %s fallback planned=%s reserved=%s migration=%s", r.Placement, planned, r.Node, job.ID)
	}
	return mc.persistMigrationJob(job)
}

func (mc *MigrationController) reservationID(job *MigrationJob) (string, string) {
	mc.migrationsMux.RLock()
	defer mc.migrationsMux.RUnlock()
	if job == nil || job.Details == nil {
		return "", ""
	}
	return job.Details.ReservationID, job.Details.ReservedNode
}

// commitMigrationReservation COMMITs once the moved pod runs on the reserved node (and, for Kueue A,
// its Workload is admitted).
func (mc *MigrationController) commitMigrationReservation(job *MigrationJob, pod *corev1.Pod) error {
	id, node := mc.reservationID(job)
	if mc.reservations == nil || id == "" || pod == nil {
		return nil
	}
	current, err := mc.k8sClient.Clientset().CoreV1().Pods(pod.Namespace).Get(job.ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("2PC commit: read moved pod %s: %w", pod.Name, err)
	}
	if current.Spec.NodeName != node {
		return fmt.Errorf("2PC commit: moved pod %s is on node %q, not on the reserved node %s", current.Name, current.Spec.NodeName, node)
	}
	if current.Status.Phase != corev1.PodRunning && current.Status.Phase != corev1.PodSucceeded {
		return fmt.Errorf("2PC commit: moved pod %s phase=%s", current.Name, current.Status.Phase)
	}
	reason := fmt.Sprintf("moved pod %s %s on %s", current.Name, current.Status.Phase, node)
	if owner := k8s.ControllerOwnerRef(current); owner != nil && owner.Kind == "Job" && mc.kueueWorkloads != nil {
		wl, err := mc.kueueWorkloads.WorkloadForOwner(job.ctx, current.Namespace, owner.UID)
		if err != nil {
			return fmt.Errorf("2PC commit: %w", err)
		}
		if wl == nil || (!wl.Admitted && current.Status.Phase != corev1.PodSucceeded) {
			return fmt.Errorf("2PC commit: moved Job %s Workload is not admitted", owner.Name)
		}
		reason = fmt.Sprintf("moved Job %s admitted (workload=%s cluster_queue=%s), %s", owner.Name, wl.Name, wl.ClusterQueue, reason)
	}
	if _, err := mc.reservations.Commit(job.ctx, id, reason); err != nil {
		return fmt.Errorf("2PC commit: %w", err)
	}
	return nil
}

// releaseMigrationReservation RELEASEs the reservation (no-op when none or already terminal).
func (mc *MigrationController) releaseMigrationReservation(job *MigrationJob, reason string) {
	id, _ := mc.reservationID(job)
	if mc.reservations == nil || id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := mc.reservations.Release(ctx, id, reason); err != nil {
		log.Printf("Migration %s: [2PC] release of %s failed (TTL expiry will end it): %v", job.ID, id, err)
	}
}

// createKueueStagePod creates (or reuses) the moved Kueue Job and waits until Kueue admits it and
// its pod exists; that pod is then followed like the bare stage pod.
func (mc *MigrationController) createKueueStagePod(job *MigrationJob, original *batchv1.Job, stagePod *corev1.Pod, checkpointPVC, stagePath, name string) (*corev1.Pod, error) {
	id, _ := mc.reservationID(job)
	trace := mc.jobTraceID(job, stagePod)
	mc.migrationsMux.RLock()
	target := job.Request.TargetNode
	states := append([]types.ContainerState(nil), job.Details.ContainerStates...)
	mc.migrationsMux.RUnlock()
	created, err := mc.k8sClient.CreateMigratedKueueJobOnce(job.ctx, original, stagePod, target, states, checkpointPVC, stagePath, name, id)
	if err != nil {
		return nil, fmt.Errorf("create moved Kueue Job: %w", err)
	}
	mc.migrationsMux.Lock()
	job.Details.KueueJobName = created.Name
	mc.migrationsMux.Unlock()
	if err := mc.persistMigrationJob(job); err != nil {
		return nil, err
	}
	logTraceTag(trace, "KueueA", "moved Job created name=%s queue=%s node=%s reservation=%s original_job=%s (suspended; Kueue admits it)",
		created.Name, created.Labels[k8s.KueueQueueLabel], target, id, original.Name)
	return mc.waitForKueueJobPod(job, created, trace)
}

func (mc *MigrationController) kueuePoll() time.Duration {
	if mc.kueuePollInterval > 0 {
		return mc.kueuePollInterval
	}
	return 3 * time.Second
}

func (mc *MigrationController) waitForKueueJobPod(job *MigrationJob, moved *batchv1.Job, trace string) (*corev1.Pod, error) {
	timeout := mc.kueueAdmissionTimeout
	if timeout <= 0 {
		timeout = stageTimeout(job)
	}
	deadline := time.Now().Add(timeout)
	admittedLogged := false
	lastState := "Workload not found yet"
	for {
		if mc.kueueWorkloads == nil {
			return nil, fmt.Errorf("Kueue Workload reader is not configured")
		}
		wl, err := mc.kueueWorkloads.WorkloadForOwner(job.ctx, moved.Namespace, moved.UID)
		switch {
		case err != nil:
			lastState = err.Error()
		case wl == nil:
			lastState = "Workload not found yet"
		case wl.Finished:
			// Kueue never resumes a finished Workload's Job: no pod will come, waiting longer cannot help.
			return nil, fmt.Errorf("moved Job %s: Kueue Workload %s is finished before any pod was created (%s)", moved.Name, wl.Name, wl.FinishedMessage)
		case !wl.Admitted:
			lastState = "Workload " + wl.Name + " pending admission"
		default:
			if !admittedLogged {
				logTraceTag(trace, "KueueA", "moved Job admitted workload=%s cluster_queue=%s job=%s", wl.Name, wl.ClusterQueue, moved.Name)
				admittedLogged = true
			}
			lastState = "Workload " + wl.Name + " admitted, pod not created yet"
			if pod, err := mc.newestJobPod(job.ctx, moved); err != nil {
				lastState = err.Error()
			} else if pod != nil {
				return pod, nil
			}
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("moved Job %s not admitted by Kueue (or no pod) within %s: %s", moved.Name, timeout, lastState)
		}
		select {
		case <-job.ctx.Done():
			return nil, job.ctx.Err()
		case <-time.After(mc.kueuePoll()):
		}
	}
}

func (mc *MigrationController) newestJobPod(ctx context.Context, moved *batchv1.Job) (*corev1.Pod, error) {
	pods, err := mc.k8sClient.Clientset().CoreV1().Pods(moved.Namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + moved.Name})
	if err != nil {
		return nil, fmt.Errorf("list pods of moved Job %s: %w", moved.Name, err)
	}
	var best *corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if owner := k8s.ControllerOwnerRef(p); owner == nil || owner.Name != moved.Name || (moved.UID != "" && owner.UID != moved.UID) {
			continue
		}
		if best == nil || p.CreationTimestamp.After(best.CreationTimestamp.Time) {
			best = p
		}
	}
	if best == nil {
		return nil, nil
	}
	return best.DeepCopy(), nil
}

// deleteStageWorkload removes an intermediate stage: its moved Job (Kueue A) or the bare stage pod.
func (mc *MigrationController) deleteStageWorkload(ctx context.Context, pod *corev1.Pod) error {
	if owner := k8s.ControllerOwnerRef(pod); owner != nil && owner.Kind == "Job" && pod.Labels["migration.ai-storage/job"] == "true" {
		err := mc.k8sClient.DeleteJob(ctx, pod.Namespace, owner.Name)
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	return mc.k8sClient.DeletePod(ctx, pod.Namespace, pod.Name)
}

// rollbackMovedKueueJob deletes a moved Kueue Job whose move did not complete, so it can never be
// admitted later and run as a duplicate of the original (which keeps running).
func (mc *MigrationController) rollbackMovedKueueJob(job *MigrationJob) bool {
	mc.migrationsMux.RLock()
	name := ""
	outputDone := false
	if job.Details != nil {
		name = job.Details.KueueJobName
		outputDone = migrationStageCompleted(job.Details, stageOutput)
	}
	mc.migrationsMux.RUnlock()
	if name == "" || outputDone || mc.k8sClient == nil || mc.k8sClient.Clientset() == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := mc.k8sClient.DeleteJob(ctx, job.Request.PodNamespace, name); err != nil && !apierrors.IsNotFound(err) {
		log.Printf("Migration %s: [KueueA] rollback delete of moved Job %s failed: %v", job.ID, name, err)
		return false
	}
	logTraceTag(mc.jobTraceID(job, nil), "KueueA", "rollback: moved Job %s deleted (move did not complete; original Job keeps running)", name)
	return true
}

// formatResourceList prints a ResourceList as "cpu=1,memory=2Gi" (sorted).
func formatResourceList(list corev1.ResourceList) string {
	names := make([]string, 0, len(list))
	for n := range list {
		names = append(names, string(n))
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		q := list[corev1.ResourceName(n)]
		parts = append(parts, n+"="+q.String())
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ",")
}
