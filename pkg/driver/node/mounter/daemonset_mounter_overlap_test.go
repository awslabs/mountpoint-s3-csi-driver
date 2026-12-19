package mounter

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

// Tests for a node with two running Mountpoint Runner Pods, which happens when two Mountpoint Runner entries match it.
// They capture klog's process-global output, so none may call t.Parallel.

func TestCheckForMultipleMountpointRunnerPodsLogsAndKeepsMountpointRunner(t *testing.T) {
	first, second := runningMountpointRunnerPod("mountpoint-runner-first"), runningMountpointRunnerPod("mountpoint-runner-second")
	dm := overlapDM(t, first, second)
	dm.mountpointRunner.Store(&mountpointRunnerPod{commDir: dm.commDirOf(*first)})
	lockMount(t, dm)
	logs := testutil.CaptureKlog(t)

	returnsPromptly(t, dm.checkForMultipleMountpointRunnerPods)

	assert.Contains(t, logs.String(), "multiple running Mountpoint Runner Pods found on node test-node (expected exactly 1, got 2: mountpoint-runner-first, mountpoint-runner-second)")
	assert.Contains(t, logs.String(), "Mounts on this node keep using mountpoint-runner-first; keep the values that place it on this node")
	assert.Equals(t, dm.commDirOf(*first), dm.mountpointRunner.Load().commDir)
}

func TestCheckForMultipleMountpointRunnerPodsWithNoneInUse(t *testing.T) {
	dm := overlapDM(t, runningMountpointRunnerPod("mountpoint-runner-first"), runningMountpointRunnerPod("mountpoint-runner-second"))
	logs := testutil.CaptureKlog(t)

	dm.checkForMultipleMountpointRunnerPods()

	assert.Contains(t, logs.String(), "None of them holds this node's mounts, so new S3 mounts on it fail until only one runs")
}

func TestDiscoverMountpointRunnerPicksMountpointRunnerInUse(t *testing.T) {
	// Listed in name order, so only the in-use rule can pick inUse over the first pod.
	first, inUse := runningMountpointRunnerPod("mountpoint-runner-a"), runningMountpointRunnerPod("mountpoint-runner-b")
	dm := overlapDM(t, first, inUse)
	entry, _ := dm.mountMap.GetOrCreate("pv-1")
	entry.CommDir = dm.commDirOf(*inUse)
	logs := testutil.CaptureKlog(t)

	assert.NoError(t, dm.DiscoverMountpointRunner(context.Background()))

	assert.Equals(t, dm.commDirOf(*inUse), dm.mountpointRunner.Load().commDir)
	assert.Equals(t, dm.commDirOf(*inUse), dm.lastCommDir)
	assert.Contains(t, logs.String(), "Using mountpoint-runner-b")
}

func TestDiscoverMountpointRunnerFailsWithNoMountpointRunnerInUse(t *testing.T) {
	dm := overlapDM(t, runningMountpointRunnerPod("mountpoint-runner-a"), runningMountpointRunnerPod("mountpoint-runner-b"))
	entry, _ := dm.mountMap.GetOrCreate("pv-1")
	entry.CommDir = dm.commDirOf(*runningMountpointRunnerPod("mountpoint-runner-gone"))
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	assert.ErrorIs(t, dm.DiscoverMountpointRunner(ctx), ErrMultipleMountpointRunnerPods)
	assert.Equals(t, (*mountpointRunnerPod)(nil), dm.mountpointRunner.Load())
}

func TestDiscoverMountpointRunnerSkipsDeletingPod(t *testing.T) {
	deleting, inUse := runningMountpointRunnerPod("mountpoint-runner-a"), runningMountpointRunnerPod("mountpoint-runner-b")
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	dm := overlapDM(t, deleting, inUse, runningMountpointRunnerPod("mountpoint-runner-c"))
	for volumeID, pod := range map[string]*corev1.Pod{"pv-1": deleting, "pv-2": inUse} {
		entry, _ := dm.mountMap.GetOrCreate(volumeID)
		entry.CommDir = dm.commDirOf(*pod)
	}

	assert.NoError(t, dm.DiscoverMountpointRunner(context.Background()))

	assert.Equals(t, dm.commDirOf(*inUse), dm.mountpointRunner.Load().commDir)
}

func TestRediscoveryKeepsItsMountpointRunnerWithoutMountLocks(t *testing.T) {
	for _, testCase := range []struct {
		name                string
		hasMountpointRunner bool
	}{
		{"after its socket is gone", true},
		{"after a failed mount request cleared it", false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			// Listed in name order, so own is picked only by matching the pod it had.
			first, own := runningMountpointRunnerPod("mountpoint-runner-a"), runningMountpointRunnerPod("mountpoint-runner-b")
			dm := overlapDM(t, first, own)
			dm.lastCommDir = dm.commDirOf(*own)
			if testCase.hasMountpointRunner {
				dm.mountpointRunner.Store(&mountpointRunnerPod{commDir: dm.lastCommDir})
			}
			lockMount(t, dm)

			var healthy bool
			returnsPromptly(t, func() { healthy = dm.checkCommDir() })

			assert.Equals(t, true, healthy)
			assert.Equals(t, dm.commDirOf(*own), dm.mountpointRunner.Load().commDir)
		})
	}
}

func TestRediscoveryPicksNoMountpointRunnerWhenItsOwnIsGone(t *testing.T) {
	dm := overlapDM(t, runningMountpointRunnerPod("mountpoint-runner-a"), runningMountpointRunnerPod("mountpoint-runner-b"))
	dm.lastCommDir = dm.commDirOf(*runningMountpointRunnerPod("mountpoint-runner-gone"))
	dm.mountpointRunner.Store(&mountpointRunnerPod{commDir: dm.lastCommDir})

	assert.Equals(t, false, dm.checkCommDir())
	assert.Equals(t, (*mountpointRunnerPod)(nil), dm.mountpointRunner.Load())
}

func overlapDM(t *testing.T, pods ...*corev1.Pod) *DaemonsetMounter {
	t.Helper()
	var objects []runtime.Object
	for _, pod := range pods {
		objects = append(objects, pod)
	}
	return &DaemonsetMounter{clientset: fake.NewSimpleClientset(objects...), nodeID: "test-node", kubeletPath: t.TempDir(), mountMap: NewMountMap()}
}

// runningMountpointRunnerPod is a running Mountpoint Runner Pod on test-node.
func runningMountpointRunnerPod(name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: mountpointRunnerNamespace, UID: types.UID(name),
			Labels: map[string]string{"app": "s3-csi-mountpoint-runner"},
		},
		Spec:   corev1.PodSpec{NodeName: "test-node"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
}

// lockMount holds a mount's lock for the rest of the test, as a mount in progress does.
func lockMount(t *testing.T, dm *DaemonsetMounter) {
	entry, _ := dm.mountMap.GetOrCreate("pv-locked")
	entry.mu.Lock()
	t.Cleanup(entry.mu.Unlock)
}

// returnsPromptly fails the test if f doesn't return within a second.
func returnsPromptly(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		f()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("did not return within a second, so it is likely waiting on a mount's lock")
	}
}
