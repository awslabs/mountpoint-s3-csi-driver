package mppod

import (
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// Labels populated on spawned Headroom Pods.
const (
	LabelHeadroomForPod = "s3.csi.aws.com/headroom-for-pod"
)

// A scheduling gate can be used on Workload Pods using a volume backed by the CSI Driver to signal the CSI Driver
// to reserve headroom for the Mountpoint Pod to serve volumes to workload.
//
// If this scheduling gate is used on a Workload Pod, the CSI Driver:
//  1. Labels the Workload Pod to use inter-pod affinity rules in the Headroom Pods
//  2. Creates Headroom Pods using a pause container with inter-pod affinity rule to the Workload Pod
//  3. Ungates the scheduling gate from the Workload Pod to let it scheduled - alongside the Headroom Pods if possible
//  4. Schedules Mountpoint Pod if necessary (i.e., the CSI Driver cannot share an existing Mountpoint Pod) into the same node as the Workload and Headroom Pods using a preempting priority class
//  5. Mountpoint Pod most likely preempts the Headroom Pods if there is no space in the node - as the Headroom Pods uses a negative priority -, or just gets scheduled if there is enough space for all pods
//  6. Deletes the Headroom Pods as soon as the Workload Pod is running or terminated - as Mountpoint Pods are already scheduled or no longer needed
const SchedulingGateReserveHeadroomForMountpointPod = "s3.csi.aws.com/reserve-headroom-for-mppod"

const headroomPodNamePrefix = "hr-"

// IsHeadroomPod returns whether given pod is a Headroom Pod.
//
// Note that, this function doesn't check the namespace, it's caller's responsibility to ensure
// the pod queried is in the correct namespace for Headroom Pods.
func IsHeadroomPod(pod *corev1.Pod) bool {
	return strings.HasPrefix(pod.Name, headroomPodNamePrefix)
}

// ShouldReserveHeadroomForMountpointPod returns whether the `workloadPod` wants to reserve headroom for a Mountpoint Pod.
func ShouldReserveHeadroomForMountpointPod(workloadPod *corev1.Pod) bool {
	return slices.ContainsFunc(workloadPod.Spec.SchedulingGates, isHeadroomSchedulingGate)
}

// UngateHeadroomSchedulingGateForWorkloadPod removes the [SchedulingGateReserveHeadroomForMountpointPod] scheduling gate from the `workloadPod`.
func UngateHeadroomSchedulingGateForWorkloadPod(workloadPod *corev1.Pod) {
	workloadPod.Spec.SchedulingGates = slices.DeleteFunc(workloadPod.Spec.SchedulingGates, isHeadroomSchedulingGate)
}

// isHeadroomSchedulingGate returns whether the `sg` equals to [SchedulingGateReserveHeadroomForMountpointPod].
func isHeadroomSchedulingGate(sg corev1.PodSchedulingGate) bool {
	return sg.Name == SchedulingGateReserveHeadroomForMountpointPod
}
