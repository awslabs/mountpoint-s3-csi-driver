package mppod

// Labels populated on spawned Mountpoint Pods.
const (
	DeprecatedLabelVolumeId = "s3.csi.aws.com/volume-id"
)

// Known list of annotations on Mountpoint Pods.
const (
	// AnnotationNeedsUnmount means the Mountpoint Pod scheduled for unmount.
	// Its the controller's responsibility to annotate a Mountpoint Pod as "needs-unmount" once
	// it has no workloads assigned to it. The controller ensures to not send new workload after the Mountpoint Pod
	// annotated with this annotation.
	// Its the node's responsibility to observe this annotation and perform unmount procedure for the Mountpoint Pod.
	AnnotationNeedsUnmount = "s3.csi.aws.com/needs-unmount"
	AnnotationVolumeId     = "s3.csi.aws.com/volume-id"
)
