package k8s

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ControllerOwnerRef returns the pod's controlling owner reference (its ReplicaSet/Deployment,
// Job, StatefulSet, or custom Workflow controller), or nil if the pod is a bare pod with no
// controller.
//
// The migration model reconstructs a single pod and deletes the original. Owner-aware handling
// now exists for Job-owned pods (see IsMigratableController): the pod is recreated on the target
// node and its owning Job is deleted on cleanup, so no resurrected original remains. For other
// controllers (ReplicaSet/Deployment, StatefulSet, Workflow) that handling does not exist yet —
// deleting the original just lets the controller recreate it, leaving both the migrated pod and a
// resurrected original (duplicate work, no request reduction) — so callers still fail closed
// (reject) for those, using this ref to identify and report the owning controller.
func ControllerOwnerRef(pod *corev1.Pod) *metav1.OwnerReference {
	if pod == nil {
		return nil
	}
	return metav1.GetControllerOf(pod)
}

// IsMigratableController reports whether the controlling owner reference is a controller type
// the migration path can handle by recreate-and-resume. Currently only Job is supported; bare
// pods (nil ref) and other controllers (ReplicaSet/Deployment, StatefulSet, Workflow) are not.
func IsMigratableController(ref *metav1.OwnerReference) bool {
	if ref == nil {
		return false
	}
	return ref.Kind == "Job"
}
