package csicontroller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
)

// HeadroomGateRemover removes V2's headroom scheduling gate (`s3.csi.aws.com/reserve-headroom-for-mppod`) from Pods.
//
// V2 removed the gate once it had created a Pod's Headroom Pods. V3 has no Headroom Pods and nothing else removes the
// gate, so a Pod that still carries it, for example from a Deployment written for V2, would stay SchedulingGated.
type HeadroomGateRemover struct {
	client.Client
}

// NewHeadroomGateRemover creates a HeadroomGateRemover.
func NewHeadroomGateRemover(c client.Client) *HeadroomGateRemover {
	return &HeadroomGateRemover{Client: c}
}

// SetupWithManager registers the remover to watch only Pods that carry the gate.
func (r *HeadroomGateRemover) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("headroom-gate-remover").
		For(&corev1.Pod{}, builder.WithPredicates(predicate.NewPredicateFuncs(hasHeadroomGate))).
		Complete(r)
}

// Reconcile removes the headroom gate from the Pod, keeping its other scheduling gates.
func (r *HeadroomGateRemover) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	log := logf.FromContext(ctx).WithValues("pod", req.NamespacedName)

	pod := &corev1.Pod{}
	if err := r.Get(ctx, req.NamespacedName, pod); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !mppod.ShouldReserveHeadroomForMountpointPod(pod) {
		return reconcile.Result{}, nil
	}

	// The optimistic lock makes a concurrent change to the Pod's gates fail with a conflict and retry, instead of
	// this patch overwriting it.
	patch := client.MergeFromWithOptions(pod.DeepCopy(), client.MergeFromWithOptimisticLock{})
	mppod.UngateHeadroomSchedulingGateForWorkloadPod(pod)
	if err := r.Patch(ctx, pod, patch); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	log.Info("Removed V2's headroom scheduling gate, which V3 doesn't use", "gate", mppod.SchedulingGateReserveHeadroomForMountpointPod)
	return reconcile.Result{}, nil
}

func hasHeadroomGate(obj client.Object) bool {
	pod, ok := obj.(*corev1.Pod)
	return ok && mppod.ShouldReserveHeadroomForMountpointPod(pod)
}
