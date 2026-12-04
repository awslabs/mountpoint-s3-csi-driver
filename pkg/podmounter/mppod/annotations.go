package mppod

// Labels populated on spawned Mountpoint Pods.
const (
	DeprecatedLabelVolumeId = "s3.csi.aws.com/volume-id"
	// LabelCSIDriverVersion is the CSI Driver's version that created the Mountpoint Pod. V2 sets it on every Mountpoint
	// Pod it creates, so V3 uses it to tell the V2 Mountpoint Pods left after an upgrade from other Pods in their namespace.
	LabelCSIDriverVersion = "s3.csi.aws.com/mounted-by-csi-driver-version"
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
