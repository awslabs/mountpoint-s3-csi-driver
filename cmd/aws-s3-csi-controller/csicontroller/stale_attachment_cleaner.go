package csicontroller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	crdv2 "github.com/awslabs/mountpoint-s3-csi-driver/pkg/api/v2"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
)

const (
	defaultCleanupInterval   = 2 * time.Minute
	staleAttachmentThreshold = 2 * time.Minute
)

// StaleAttachmentCleaner handles periodic cleanup of stale workload attachments in case reconciler missed pod deletion event.
type StaleAttachmentCleaner struct {
	reconciler      *Reconciler
	cleanupInterval time.Duration
	// Already-empty S3PodAttachments (UID to resourceVersion) seen on the previous pass and on this pass
	emptyBefore, emptyNow map[types.UID]string
}

type StaleAttachmentCleanerOption func(*StaleAttachmentCleaner)

func WithCleanupInterval(interval time.Duration) StaleAttachmentCleanerOption {
	return func(cm *StaleAttachmentCleaner) {
		cm.cleanupInterval = interval
	}
}

// NewStaleAttachmentCleaner creates a new StaleAttachmentCleaner
func NewStaleAttachmentCleaner(reconciler *Reconciler, opts ...StaleAttachmentCleanerOption) *StaleAttachmentCleaner {
	cm := &StaleAttachmentCleaner{
		reconciler:      reconciler,
		cleanupInterval: defaultCleanupInterval,
		emptyNow:        map[types.UID]string{},
	}
	for _, opt := range opts {
		opt(cm)
	}
	return cm
}

// Cleaner should only be running one instance at a time, so needs to opt into leader election.
func (cm *StaleAttachmentCleaner) NeedLeaderElection() bool {
	return true
}

// Start begins the periodic cleanup process
func (cm *StaleAttachmentCleaner) Start(ctx context.Context) error {
	log := logf.FromContext(ctx)
	log.Info("Starting stale attachment cleaner")

	ticker := time.NewTicker(cm.cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			log.Info("Completed stale attachment cleaner")
			return nil
		case <-ticker.C:
			if err := cm.RunCleanup(ctx); err != nil {
				log.Error(err, "Failed to run cleanup")
			}
		}
	}
}

// RunCleanup cleans up stale attachments and Headroom/Mountpoint Pods.
func (cm *StaleAttachmentCleaner) RunCleanup(ctx context.Context) error {
	log := logf.FromContext(ctx)

	// Get all pods in the cluster
	podList := &corev1.PodList{}
	if err := cm.reconciler.List(ctx, podList); err != nil {
		return err
	}

	// Create a map of existing pod UIDs for quick lookup
	existingPods := make(map[string]*corev1.Pod)
	for _, pod := range podList.Items {
		existingPods[string(pod.UID)] = &pod
	}

	if cm.reconciler.isHeadroomForMountpointPodsFeatureEnabled() {
		if err := cm.cleanupStaleHeadroomPods(ctx, existingPods); err != nil {
			log.Error(err, "Error cleaning up stale Headroom Pods")
		}
	}

	// Get all MountpointS3PodAttachments
	s3paList := &crdv2.MountpointS3PodAttachmentList{}
	if err := cm.reconciler.List(ctx, s3paList); err != nil {
		return err
	}

	cm.emptyBefore, cm.emptyNow = cm.emptyNow, map[types.UID]string{}

	// Before cleanupStaleWorkloads, as it removes Mountpoint Pods from s3paList even if saving fails
	if err := cm.cleanupOrphanedMountpointPods(ctx, existingPods, s3paList); err != nil {
		log.Error(err, "Error cleaning up orphaned Mountpoint Pods")
	}

	// Check each S3PodAttachment for stale workload references
	for _, s3pa := range s3paList.Items {
		if err := cm.cleanupStaleWorkloads(ctx, &s3pa, existingPods); err != nil {
			log.Error(err, "Error cleaning up S3PodAttachment", "s3pa", s3pa.Name)
			continue
		}
	}

	return nil
}

// cleanupStaleWorkloads removes stale workload references from a single S3PodAttachment.
// A workload reference is considered stale if the referenced Pod no longer exists in the cluster
// and the attachment is older than staleAttachmentThreshold (this is to avoid race condition with reconciler).
// Workload references to a Mountpoint Pod that no longer exists are removed too, once all of them are older than staleAttachmentThreshold.
// If a Mountpoint Pod has zero attachments after cleanup, its entry in S3PodAttachment is deleted and "s3.csi.aws.com/needs-unmount" annotation is added.
// If S3PodAttachment has no remaining Mountpoint Pods, the entire S3PodAttachment is deleted.
func (cm *StaleAttachmentCleaner) cleanupStaleWorkloads(ctx context.Context, s3pa *crdv2.MountpointS3PodAttachment, existingPods map[string]*corev1.Pod) error {
	log := logf.FromContext(ctx).WithValues("s3pa", s3pa.Name)
	fieldFilters := fieldFiltersForS3PodAttachment(s3pa)
	// The matching UID in the informer cache satisfies this expectation; a stale snapshot cannot clear a replacement's expectation.
	if cm.reconciler.s3paExpectations.clearIfObserved(fieldFilters, s3pa.UID) {
		log.Info("MountpointS3PodAttachment creation is pending, removing from pending")
	}
	// Only delete an already-empty S3PodAttachment if it was unchanged since the previous pass, to avoid racing the reconciler
	if !hasWorkloads(s3pa) && cm.emptyBefore[s3pa.UID] != s3pa.ResourceVersion {
		cm.emptyNow[s3pa.UID] = s3pa.ResourceVersion
		return nil
	}

	modified := false
	var needsUnmount []string
	var staleWorkloads []crdv2.WorkloadAttachment

	now := time.Now().UTC()

	// Check each mountpoint pod's attachments
	for mpPodName, attachments := range s3pa.Spec.MountpointS3PodAttachments {
		var validAttachments []crdv2.WorkloadAttachment
		hasNewAttachment := false

		for _, attachment := range attachments {
			// Check if pod exists and attachment is not too new
			_, exists := existingPods[attachment.WorkloadPodUID]
			isStale := now.Sub(attachment.AttachmentTime.Time) > staleAttachmentThreshold
			hasNewAttachment = hasNewAttachment || !isStale

			if exists || !isStale {
				validAttachments = append(validAttachments, attachment)
			} else {
				modified = true
				log.Info("Removing stale workload reference",
					"workloadUID", attachment.WorkloadPodUID,
					"mountpointPod", mpPodName,
					"attachmentAge", now.Sub(attachment.AttachmentTime.Time))
			}
		}

		// Check if Mountpoint Pod exists, unless an attachment is too new as its Mountpoint Pod might not be cached yet
		if len(validAttachments) > 0 && !hasNewAttachment {
			_, err := cm.reconciler.getMountpointPod(ctx, mpPodName)
			if err != nil {
				if !apierrors.IsNotFound(err) {
					return err
				}
				modified = true
				log.Info("Removing workload references to missing Mountpoint Pod",
					"mountpointPod", mpPodName)
				staleWorkloads = append(staleWorkloads, validAttachments...)
				validAttachments = nil
			}
		}

		if len(validAttachments) == 0 {
			needsUnmount = append(needsUnmount, mpPodName)
			delete(s3pa.Spec.MountpointS3PodAttachments, mpPodName)
		} else {
			s3pa.Spec.MountpointS3PodAttachments[mpPodName] = validAttachments
		}
	}

	// Delete the S3PodAttachment once it has no Mountpoint Pods, even if it was already empty (e.g. an interrupted reconciler teardown)
	if len(s3pa.Spec.MountpointS3PodAttachments) == 0 {
		reason := cleanerReasonEmptyOnArrival
		if modified {
			reason = cleanerReasonEmptiedByCleaner
		}
		if err := cm.reconciler.deleteS3PodAttachment(ctx, s3pa, reason, log); err != nil {
			return fmt.Errorf("Failed to delete MountpointS3PodAttachment %q (%s): %w", s3pa.Name, reason, err)
		}
	} else if modified || len(needsUnmount) > 0 {
		// Update the S3PodAttachment if modified
		if err := cm.reconciler.Update(ctx, s3pa); err != nil {
			return err
		}
	}

	// Reconcile workloads of missing Mountpoint Pods again, so they get a new Mountpoint Pod
	for _, attachment := range staleWorkloads {
		workloadPod, exists := existingPods[attachment.WorkloadPodUID]
		if !exists {
			continue
		}
		select {
		case cm.reconciler.staleWorkloads <- event.GenericEvent{Object: workloadPod}:
		default:
			log.Info("Failed to requeue workload pod, it will be reconciled on its next update",
				"workloadUID", attachment.WorkloadPodUID)
		}
	}

	// Annotate only once removed, to avoid racing a reconcile that assigns a new workload to them
	for _, mpPodName := range needsUnmount {
		if err := cm.reconciler.addNeedsUnmountAnnotation(ctx, mpPodName, log); err != nil {
			return err
		}
	}

	return nil
}

// cleanupOrphanedMountpointPods adds "s3.csi.aws.com/needs-unmount" annotation to orphaned Mountpoint Pods.
//
// A Mountpoint Pod is considered orphaned if no S3PodAttachment references it and it is older than staleAttachmentThreshold
// (e.g. the controller failed to annotate it after removing it from its S3PodAttachment).
func (cm *StaleAttachmentCleaner) cleanupOrphanedMountpointPods(ctx context.Context, existingPods map[string]*corev1.Pod, s3paList *crdv2.MountpointS3PodAttachmentList) error {
	log := logf.FromContext(ctx)

	referencedPods := make(map[string]bool)
	for _, s3pa := range s3paList.Items {
		for mpPodName := range s3pa.Spec.MountpointS3PodAttachments {
			referencedPods[mpPodName] = true
		}
	}

	now := time.Now().UTC()

	for _, pod := range existingPods {
		// Skip if not in Mountpoint namespace or a Headroom Pod
		if !cm.reconciler.isInMountpointNamespace(pod) || mppod.IsHeadroomPod(pod) {
			continue
		}

		// Skip if referenced, already annotated or too new as its S3PodAttachment might not be in the cache yet
		if referencedPods[pod.Name] || pod.Annotations[mppod.AnnotationNeedsUnmount] == "true" ||
			now.Sub(pod.CreationTimestamp.Time) <= staleAttachmentThreshold {
			continue
		}

		log.Info("Adding "+mppod.AnnotationNeedsUnmount+" annotation to orphaned Mountpoint Pod",
			"mountpointPod", pod.Name)
		if err := cm.reconciler.addNeedsUnmountAnnotation(ctx, pod.Name, log); err != nil {
			log.Error(err, "Failed to annotate orphaned Mountpoint Pod",
				"mountpointPod", pod.Name)
			continue
		}
	}

	return nil
}

// hasWorkloads returns whether any Mountpoint Pod in the S3PodAttachment has a workload attached.
func hasWorkloads(s3pa *crdv2.MountpointS3PodAttachment) bool {
	for _, attachments := range s3pa.Spec.MountpointS3PodAttachments {
		if len(attachments) > 0 {
			return true
		}
	}
	return false
}

// cleanupStaleHeadroomPods removes stale Headroom Pods.
//
// A Headroom Pod is considered stale if the Workload Pod referenced by the [mppod.LabelHeadroomForPod] label
// no longer exists in the cluster, or it is past scheduling (see [Reconciler.shouldDeleteHeadroomPodForTheWorkloadPod]).
func (cm *StaleAttachmentCleaner) cleanupStaleHeadroomPods(ctx context.Context, existingPods map[string]*corev1.Pod) error {
	log := logf.FromContext(ctx)

	for _, pod := range existingPods {
		// Skip if not in Mountpoint namespace or not a Headroom Pod
		if !cm.reconciler.isInMountpointNamespace(pod) || !mppod.IsHeadroomPod(pod) {
			continue
		}

		workloadPodUID, _ := pod.Labels[mppod.LabelHeadroomForPod]
		if workloadPodUID == "" {
			log.Info("Headroom Pod missing workload pod UID label, skipping",
				"headroomPod", pod.Name)
			continue
		}

		workloadPod, exists := existingPods[workloadPodUID]
		if !exists || cm.reconciler.shouldDeleteHeadroomPodForTheWorkloadPod(workloadPod) {
			log.Info("Deleting stale Headroom Pod",
				"headroomPod", pod.Name,
				"workloadPodUID", workloadPodUID)

			if err := cm.reconciler.Delete(ctx, pod); err != nil {
				log.Error(err, "Failed to delete stale Headroom Pod",
					"headroomPod", pod.Name,
					"workloadPodUID", workloadPodUID)
				continue
			}
		}
	}

	return nil
}
