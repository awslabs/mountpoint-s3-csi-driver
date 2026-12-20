package csicontroller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

const testMountpointNamespace = "mount-s3"

func TestCacheOptionsStripManagedFields(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:          "pod",
		ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
	}}

	out, err := CacheOptions(testMountpointNamespace).DefaultTransform(pod)
	assert.NoError(t, err)
	assert.Equals(t, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod"}}, out)
}

func testPod(namespace string, volumes ...corev1.Volume) *corev1.Pod {
	now := metav1.Now()
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "pod",
			Namespace:         namespace,
			UID:               "pod-uid",
			ResourceVersion:   "42",
			DeletionTimestamp: &now,
			Labels:            map[string]string{"app": "test"},
			Annotations:       map[string]string{"big": "annotation"},
			ManagedFields:     []metav1.ManagedFieldsEntry{{Manager: "kubectl"}},
		},
		Spec: corev1.PodSpec{
			NodeName:   "node",
			Volumes:    volumes,
			Containers: []corev1.Container{{Name: "app", Image: "app:latest"}},
		},
		Status: corev1.PodStatus{
			Phase:             corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{{Name: "app", Ready: true}},
		},
	}
}

func transform(t *testing.T, in any) any {
	t.Helper()
	out, err := transformPod(testMountpointNamespace)(in)
	assert.NoError(t, err)
	return out
}

func TestTransformPodStubsWorkloadPodWithoutPVC(t *testing.T) {
	pod := testPod("default", corev1.Volume{Name: "config", VolumeSource: corev1.VolumeSource{
		ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "config"}},
	}})
	want := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              pod.Name,
			Namespace:         pod.Namespace,
			UID:               pod.UID,
			ResourceVersion:   pod.ResourceVersion,
			DeletionTimestamp: pod.DeletionTimestamp,
			Labels:            pod.Labels,
		},
		Spec:   corev1.PodSpec{NodeName: "node"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}

	assert.Equals(t, want, transform(t, pod))
}

func TestTransformPodKeepsPodsTheControllerReconciles(t *testing.T) {
	pvcVolume := corev1.Volume{Name: "s3", VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "s3-pvc"},
	}}

	gatedPod := testPod("default")
	gatedPod.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: mppod.SchedulingGateReserveHeadroomForMountpointPod}}

	tests := []struct {
		name string
		pod  *corev1.Pod
	}{
		{"workload Pod with a PVC volume", testPod("default", pvcVolume)},
		{"Pod in the Mountpoint namespace", testPod(testMountpointNamespace)},
		{"workload Pod with the headroom scheduling gate", gatedPod},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := tt.pod.DeepCopy()
			want.ManagedFields = nil

			assert.Equals(t, want, transform(t, tt.pod))
		})
	}
}

func TestTransformPodPassesThroughOtherObjects(t *testing.T) {
	tombstone := "not a Pod"
	assert.Equals(t, tombstone, transform(t, tombstone))
}
