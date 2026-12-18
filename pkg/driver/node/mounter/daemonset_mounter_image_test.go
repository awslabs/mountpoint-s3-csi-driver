package mounter_test

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

const (
	imageA = "registry.example/aws-mountpoint-s3-csi-driver:v3.0.0"
	imageB = "registry.example/aws-mountpoint-s3-csi-driver:v3.1.0"
)

// setMountpointRunnerPodImage sets the Mountpoint Runner Pod's image, then re-runs discovery, which reads it.
func (testCtx *dmTestCtx) setMountpointRunnerPodImage(image string) {
	testCtx.t.Helper()
	pods := testCtx.client.CoreV1().Pods("kube-system")
	list, err := pods.List(testCtx.ctx, metav1.ListOptions{})
	assert.NoError(testCtx.t, err)
	pod := &list.Items[0]
	pod.Spec.Containers = []corev1.Container{{Name: "mountpoint-runner", Image: image}}
	_, err = pods.Update(testCtx.ctx, pod, metav1.UpdateOptions{})
	assert.NoError(testCtx.t, err)
	assert.NoError(testCtx.t, testCtx.dm.DiscoverMountpointRunner(testCtx.ctx))
}

func TestDaemonsetMounterImageMismatch(t *testing.T) {
	t.Run("Warns once on discovery when the images differ, and still mounts and refreshes credentials", func(t *testing.T) {
		t.Setenv("CSI_NODE_IMAGE", imageB)
		testCtx := setupDM(t)
		logs := testutil.CaptureKlog(t)
		testCtx.setMountpointRunnerPodImage(imageA) // runs discovery

		assert.Contains(t, logs.String(), "image mismatch on node "+testCtx.nodeName)
		for _, step := range []string{
			"kubectl cordon " + testCtx.nodeName,
			"kubectl drain " + testCtx.nodeName + " --ignore-daemonsets",
			"-l app=s3-csi-mountpoint-runner --field-selector spec.nodeName=" + testCtx.nodeName,
			"kubectl uncordon " + testCtx.nodeName,
		} {
			assert.Contains(t, logs.String(), step)
		}
		assert.Equals(t, false, strings.Contains(logs.String(), "s3-csi-node,"))

		// Mounts don't log it again.
		logs.Reset()
		testCtx.mountAndServe(testCtx.podUID, nil) // fails the test if the mount is refused
		// The kubelet's republish, which refreshes credentials, is served too.
		assert.NoError(t, testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, testCtx.targetPath(testCtx.podUID),
			testCtx.driverProvideCtx(testCtx.podUID), nil, mountpoint.ParseArgs(nil), "", nil))
		assert.Equals(t, false, strings.Contains(logs.String(), "image mismatch"))
	})

	t.Run("Doesn't warn when the images match", func(t *testing.T) {
		t.Setenv("CSI_NODE_IMAGE", imageA)
		testCtx := setupDM(t)
		logs := testutil.CaptureKlog(t)
		testCtx.setMountpointRunnerPodImage(imageA)

		testCtx.mountAndServe(testCtx.podUID, nil)

		assert.Equals(t, false, strings.Contains(logs.String(), "image mismatch"))
	})
}
