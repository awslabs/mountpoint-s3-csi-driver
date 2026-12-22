package csicontroller

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	crdv2 "github.com/awslabs/mountpoint-s3-csi-driver/pkg/api/v2"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
)

// Drain-only cleanup cadence. The threshold guards against racing a freshly-created attachment: an
// attachment younger than this is left alone even if its workload pod isn't found yet.
const (
	drainCleanupInterval          = 2 * time.Minute
	drainStaleAttachmentThreshold = 2 * time.Minute
)

// Reasons the cleaner deletes a MountpointS3PodAttachment, logged as the "reason" field.
const (
	cleanerReasonEmptyOnArrival   = "cleaner found the S3PodAttachment already empty (likely an interrupted reconciler teardown)"
	cleanerReasonEmptiedByCleaner = "cleaner removed the last stale workload"
)

// DrainStaleAttachmentCleaner is the only thing the controller runs.
//
// During a V2 -> V3 upgrade, existing V2 Mountpoint Pods must still be drained cleanly when their
// workloads terminate — otherwise they would hang indefinitely. The cleaner runs a single periodic
// sweep that:
//
//   - Removes stale workload UIDs (whose pods no longer exist or have finished) from each MountpointS3PodAttachment
//     (S3PA). When a Mountpoint Pod is left with no workloads, it annotates that pod with
//     `needs-unmount` (so the node unmounts it) and drops it from the S3PA; when an S3PA is left with
//     no Mountpoint Pods, it deletes the S3PA.
//   - Deletes completed (Succeeded) V2 Mountpoint Pods.
//   - Deletes V2 Mountpoint Pods still Pending that no S3PA references, as nothing will ever use them.
//   - Deletes leftover V2 Headroom Pods once their workload is gone or past scheduling.
type DrainStaleAttachmentCleaner struct {
	client.Client
	mountpointNamespace string
}

// NewDrainStaleAttachmentCleaner creates a DrainStaleAttachmentCleaner.
func NewDrainStaleAttachmentCleaner(c client.Client, mountpointNamespace string) *DrainStaleAttachmentCleaner {
	return &DrainStaleAttachmentCleaner{Client: c, mountpointNamespace: mountpointNamespace}
}

// Start runs the periodic cleanup loop until the context is cancelled. Satisfies manager.Runnable.
func (cm *DrainStaleAttachmentCleaner) Start(ctx context.Context) error {
	log := logf.FromContext(ctx)
	log.Info("Starting drain-only stale attachment cleaner")

	ticker := time.NewTicker(drainCleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Info("Completed drain-only stale attachment cleaner")
			return nil
		case <-ticker.C:
			if err := cm.RunCleanup(ctx); err != nil {
				log.Error(err, "Failed to run drain-only cleanup")
			}
		}
	}
}

// RunCleanup performs a single drain sweep: prune stale S3PA workload references, delete completed
// Mountpoint Pods, and delete leftover Headroom Pods.
func (cm *DrainStaleAttachmentCleaner) RunCleanup(ctx context.Context) error {
	log := logf.FromContext(ctx)

	podList := &corev1.PodList{}
	if err := cm.List(ctx, podList); err != nil {
		return err
	}
	// Create a map of existing pod UIDs for quick lookup
	existingPods := make(map[string]*corev1.Pod)
	for _, pod := range podList.Items {
		existingPods[string(pod.UID)] = &pod
	}

	// Delete leftover V2 Headroom Pods once their workload is gone or past scheduling. Best-effort:
	// per-pod failures are logged inside and don't abort the sweep.
	cm.cleanupStaleHeadroomPods(ctx, existingPods)

	// Delete completed (Succeeded) V2 Mountpoint Pods. V3 never gives them a new workload, so once
	// they've cleanly unmounted and exited there is nothing left to keep them around.
	// Best-effort: per-pod failures are logged inside and don't abort the sweep.
	cm.cleanupSucceededMountpointPods(ctx, existingPods)

	s3paList := &crdv2.MountpointS3PodAttachmentList{}
	if err := cm.List(ctx, s3paList); err != nil {
		return err
	}
	// Read before the loop below changes the S3PAs, so a Mountpoint Pod it drops is deleted on the next sweep, once the
	// API no longer references it either.
	referenced := referencedMountpointPods(s3paList.Items)

	for i := range s3paList.Items {
		if err := cm.cleanupStaleWorkloads(ctx, &s3paList.Items[i], existingPods); err != nil {
			log.Error(err, "Error cleaning up S3PodAttachment", "s3pa", s3paList.Items[i].Name)
			continue
		}
	}

	// Best-effort: per-pod failures are logged inside and don't abort the sweep.
	cm.cleanupUnreferencedPendingMountpointPods(ctx, existingPods, referenced)

	return nil
}

// cleanupStaleWorkloads prunes dead workload references from a S3PA.
//
// An S3PA maps each Mountpoint Pod to the list of workloads it serves. A workload reference is
// considered stale when BOTH:
//   - its workload pod no longer exists in the cluster, or has finished (Succeeded or Failed), and
//   - the attachment is older than drainStaleAttachmentThreshold
//
// The cleanup then cascades:
//   - Stale references are dropped from the Mountpoint Pod's workload list.
//   - If that leaves a Mountpoint Pod with zero workloads, it is annotated needs-unmount (so the
//     node unmounts it) and removed from the S3PA.
//   - If that leaves the S3PA with zero Mountpoint Pods, the whole S3PA is deleted; otherwise the
//     S3PA is updated in place.
func (cm *DrainStaleAttachmentCleaner) cleanupStaleWorkloads(ctx context.Context, s3pa *crdv2.MountpointS3PodAttachment, existingPods map[string]*corev1.Pod) error {
	log := logf.FromContext(ctx).WithValues("s3pa", s3pa.Name)
	modified := false
	now := time.Now().UTC()

	for mpPodName, attachments := range s3pa.Spec.MountpointS3PodAttachments {
		var validAttachments []crdv2.WorkloadAttachment
		for _, attachment := range attachments {
			workloadPod, exists := existingPods[attachment.WorkloadPodUID]
			// A Pod that has finished (phase Succeeded or Failed, e.g. a Job's Pod) still exists in the API,
			// but the kubelet has already unmounted its volumes, so it no longer uses this attachment.
			inUse := exists && workloadPod.Status.Phase != corev1.PodSucceeded && workloadPod.Status.Phase != corev1.PodFailed
			isStale := now.Sub(attachment.AttachmentTime.Time) > drainStaleAttachmentThreshold
			if inUse || !isStale {
				validAttachments = append(validAttachments, attachment)
			} else {
				modified = true
				log.Info("Removing stale workload reference",
					"workloadUID", attachment.WorkloadPodUID, "mountpointPod", mpPodName,
					"attachmentAge", now.Sub(attachment.AttachmentTime.Time))
			}
		}

		if len(validAttachments) == 0 {
			if err := cm.addNeedsUnmountAnnotation(ctx, mpPodName, log); err != nil {
				return err
			}
			delete(s3pa.Spec.MountpointS3PodAttachments, mpPodName)
		} else {
			s3pa.Spec.MountpointS3PodAttachments[mpPodName] = validAttachments
		}
	}

	// Delete the S3PodAttachment once it has no Mountpoint Pods, even if it was already empty (e.g. a V2 reconciler teardown
	// interrupted by the upgrade).
	if len(s3pa.Spec.MountpointS3PodAttachments) == 0 {
		reason := cleanerReasonEmptyOnArrival
		if modified {
			reason = cleanerReasonEmptiedByCleaner
		}
		if err := cm.deleteS3PodAttachment(ctx, s3pa); err != nil {
			return fmt.Errorf("failed to delete MountpointS3PodAttachment (%s): %w", reason, err)
		}
		log.Info("Deleted MountpointS3PodAttachment", "reason", reason)
		return nil
	}

	// Update the S3PodAttachment if modified
	if modified {
		return cm.Update(ctx, s3pa)
	}
	return nil
}

// cleanupSucceededMountpointPods deletes V2 Mountpoint Pods that have completed (Succeeded).
// Best-effort: per-pod delete failures are logged and skipped, so it returns nothing.
func (cm *DrainStaleAttachmentCleaner) cleanupSucceededMountpointPods(ctx context.Context, existingPods map[string]*corev1.Pod) {
	log := logf.FromContext(ctx)

	for _, pod := range existingPods {
		if !cm.isInMountpointNamespace(pod) || mppod.IsHeadroomPod(pod) {
			continue
		}
		if pod.Status.Phase != corev1.PodSucceeded {
			continue
		}
		if err := cm.Delete(ctx, pod); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			log.Error(err, "Failed to delete succeeded Mountpoint Pod", "mountpointPod", pod.Name)
			continue
		}
		log.Info("Deleted succeeded Mountpoint Pod", "mountpointPod", pod.Name)
	}
}

// cleanupUnreferencedPendingMountpointPods deletes V2 Mountpoint Pods that are still Pending and that no S3PA
// references.
//
// V3 never sends a V2 Mountpoint Pod its mount options, so one still Pending at the upgrade, for example for want of a
// pod slot, never serves a volume. Once its workload is gone the S3PA drops it, and nothing else would delete it: the
// CSI node only handles Mountpoint Pods on its node, which a Pending one isn't on yet. A Pending Pod runs no
// Mountpoint, so deleting it can't break a mount. Pods younger than drainStaleAttachmentThreshold are kept, since a V2
// controller still running during the upgrade creates a Mountpoint Pod before the S3PA that references it. Only Pods
// with the label V2 sets on every Mountpoint Pod it creates are considered, so other Pods in the namespace are left alone.
func (cm *DrainStaleAttachmentCleaner) cleanupUnreferencedPendingMountpointPods(ctx context.Context, existingPods map[string]*corev1.Pod, referenced map[string]bool) {
	log := logf.FromContext(ctx)
	now := time.Now().UTC()
	for _, pod := range existingPods {
		if !cm.isInMountpointNamespace(pod) || mppod.IsHeadroomPod(pod) {
			continue
		}
		if _, isMountpointPod := pod.Labels[mppod.LabelCSIDriverVersion]; !isMountpointPod {
			continue
		}
		if pod.Status.Phase != corev1.PodPending || referenced[pod.Name] {
			continue
		}
		if now.Sub(pod.CreationTimestamp.Time) <= drainStaleAttachmentThreshold {
			continue
		}
		if err := cm.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			log.Error(err, "Failed to delete unreferenced Pending Mountpoint Pod", "mountpointPod", pod.Name)
			continue
		}
		log.Info("Deleted Pending Mountpoint Pod that no MountpointS3PodAttachment references", "mountpointPod", pod.Name)
	}
}

// referencedMountpointPods returns the names of the Mountpoint Pods that the S3PAs reference.
func referencedMountpointPods(s3pas []crdv2.MountpointS3PodAttachment) map[string]bool {
	referenced := map[string]bool{}
	for _, s3pa := range s3pas {
		for mpPodName := range s3pa.Spec.MountpointS3PodAttachments {
			referenced[mpPodName] = true
		}
	}
	return referenced
}

// cleanupStaleHeadroomPods deletes leftover V2 Headroom Pods whose referenced workload no longer
// exists or is past scheduling.
func (cm *DrainStaleAttachmentCleaner) cleanupStaleHeadroomPods(ctx context.Context, existingPods map[string]*corev1.Pod) {
	log := logf.FromContext(ctx)

	for _, pod := range existingPods {
		if !cm.isInMountpointNamespace(pod) || !mppod.IsHeadroomPod(pod) {
			continue
		}

		workloadPodUID := pod.Labels[mppod.LabelHeadroomForPod]
		if workloadPodUID == "" {
			log.Info("Headroom Pod missing workload pod UID label, skipping", "headroomPod", pod.Name)
			continue
		}

		workloadPod, exists := existingPods[workloadPodUID]
		if !exists || shouldDeleteHeadroomPodForTheWorkloadPod(workloadPod) {
			log.Info("Deleting stale Headroom Pod", "headroomPod", pod.Name, "workloadPodUID", workloadPodUID)
			if err := cm.Delete(ctx, pod); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				log.Error(err, "Failed to delete stale Headroom Pod", "headroomPod", pod.Name, "workloadPodUID", workloadPodUID)
				continue
			}
		}
	}
}

// addNeedsUnmountAnnotation annotates the Mountpoint Pod with `needs-unmount`, triggering the CSI
// node to cleanly unmount so the pod exits Succeeded.
func (cm *DrainStaleAttachmentCleaner) addNeedsUnmountAnnotation(ctx context.Context, mpPodName string, log logr.Logger) error {
	// Get the pod
	mpPod := &corev1.Pod{}
	err := cm.Get(ctx, types.NamespacedName{Namespace: cm.mountpointNamespace, Name: mpPodName}, mpPod)
	if err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Failed to find Mountpoint Pod - ignoring")
			return nil
		}
		log.Error(err, "Failed to get Pod")
		return err
	}

	if mpPod.Annotations == nil {
		mpPod.Annotations = make(map[string]string)
	}
	mpPod.Annotations[mppod.AnnotationNeedsUnmount] = "true"

	// Update the pod
	err = cm.Update(ctx, mpPod)
	if err != nil {
		log.Error(err, "Failed to update Mountpoint Pod")
		return err
	}

	return nil
}

// deleteS3PodAttachment deletes the S3PA with a resourceVersion precondition so a concurrent
// modification causes a 409 Conflict (retried next sweep) rather than a lost update.
func (cm *DrainStaleAttachmentCleaner) deleteS3PodAttachment(ctx context.Context, s3pa *crdv2.MountpointS3PodAttachment) error {
	return cm.Delete(ctx, s3pa, client.Preconditions{ResourceVersion: &s3pa.ResourceVersion})
}

// isInMountpointNamespace reports whether `pod` is in the Mountpoint namespace.
func (cm *DrainStaleAttachmentCleaner) isInMountpointNamespace(pod *corev1.Pod) bool {
	return pod.Namespace == cm.mountpointNamespace
}

// SetupWithManager registers the cleaner as a manager Runnable.
func (cm *DrainStaleAttachmentCleaner) SetupWithManager(mgr ctrl.Manager) error {
	return mgr.Add(cm)
}

// shouldDeleteHeadroomPodForTheWorkloadPod returns whether Headroom Pods for `workloadPod` should be
// deleted: once the workload is terminating, or has moved past its Pending phase.
func shouldDeleteHeadroomPodForTheWorkloadPod(workloadPod *corev1.Pod) bool {
	if workloadPod.DeletionTimestamp != nil {
		// Workload Pod is terminating, we no longer need any Headroom Pods.
		return true
	}
	if workloadPod.Spec.NodeName != "" {
		// Workload Pod is scheduled; drop Headroom Pods once it starts running (past "Pending").
		return workloadPod.Status.Phase != corev1.PodPending
	}
	return false
}
