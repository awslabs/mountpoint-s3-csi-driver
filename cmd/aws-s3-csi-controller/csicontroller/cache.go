package csicontroller

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
)

// CacheOptions returns the cache options for the controller's manager.
//
// The controller watches every Pod in the cluster, so its informer cache holds a copy of each one, and its memory
// grows with the number of Pods in the cluster. Most of that copy is data the controller never reads:
//   - `managedFields` on every object.
//   - The spec and status of workload Pods without a PersistentVolumeClaim volume, which
//     [Reconciler.reconcileWorkloadPod] ignores because they can't use a volume of the CSI Driver, unless they
//     carry the headroom scheduling gate, which the reconciler removes.
//
// We strip both before objects enter the cache. Pod volumes are immutable, and scheduling gates can only be removed
// after a Pod is created, so a workload Pod we reduce never gets a PersistentVolumeClaim volume or the gate later.
//
// If the controller starts reading another field of the workload Pods we reduce, [stubPod] must keep that field.
func CacheOptions(mountpointNamespace string) cache.Options {
	return cache.Options{
		DefaultTransform: cache.TransformStripManagedFields(),
		ByObject: map[client.Object]cache.ByObject{
			&corev1.Pod{}: {Transform: transformPod(mountpointNamespace)},
		},
	}
}

// transformPod returns a transform that strips `managedFields` from all Pods, and reduces workload Pods the
// controller ignores to the metadata it needs to tell they exist.
func transformPod(mountpointNamespace string) toolscache.TransformFunc {
	stripManagedFields := cache.TransformStripManagedFields()
	return func(in any) (any, error) {
		out, err := stripManagedFields(in)
		if err != nil {
			return nil, err
		}

		pod, ok := out.(*corev1.Pod)
		if !ok || pod.Namespace == mountpointNamespace || hasPersistentVolumeClaimVolume(pod) ||
			mppod.ShouldReserveHeadroomForMountpointPod(pod) {
			return out, nil
		}

		return stubPod(pod), nil
	}
}

// stubPod returns the parts of a workload `pod` the controller reads for a Pod it doesn't reconcile:
// its identity, to tell whether the Pod still exists, plus its node and phase for logs.
func stubPod(pod *corev1.Pod) *corev1.Pod {
	return &corev1.Pod{
		TypeMeta: pod.TypeMeta,
		ObjectMeta: metav1.ObjectMeta{
			Name:              pod.Name,
			Namespace:         pod.Namespace,
			UID:               pod.UID,
			ResourceVersion:   pod.ResourceVersion,
			Generation:        pod.Generation,
			CreationTimestamp: pod.CreationTimestamp,
			DeletionTimestamp: pod.DeletionTimestamp,
			Labels:            pod.Labels,
			OwnerReferences:   pod.OwnerReferences,
		},
		Spec: corev1.PodSpec{
			NodeName: pod.Spec.NodeName,
		},
		Status: corev1.PodStatus{
			Phase: pod.Status.Phase,
		},
	}
}

func hasPersistentVolumeClaimVolume(pod *corev1.Pod) bool {
	for _, vol := range pod.Spec.Volumes {
		if vol.PersistentVolumeClaim != nil {
			return true
		}
	}
	return false
}
