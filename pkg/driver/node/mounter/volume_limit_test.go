package mounter

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	mountutils "k8s.io/mount-utils"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/cluster"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/credentialprovider"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint"
	mpmounter "github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint/mounter"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

// Some of these tests capture klog's process-global output, so none may call t.Parallel.

func TestVolumeLimit(t *testing.T) {
	ctx := context.Background()

	t.Run("is the running Mountpoint Runner's label", func(t *testing.T) {
		dm := limitDM(t, withLimit(runningMountpointRunnerPod("mountpoint-runner"), "5"))
		dm.SetFallbackVolumeLimit(2)
		assert.NoError(t, dm.DiscoverMountpointRunner(ctx))
		assert.Equals(t, int64(5), volumeLimit(t, dm))
	})

	t.Run("is no limit from a Mountpoint Runner labeled 0", func(t *testing.T) {
		dm := limitDM(t, withLimit(runningMountpointRunnerPod("mountpoint-runner"), "0"))
		dm.SetFallbackVolumeLimit(2)
		assert.NoError(t, dm.DiscoverMountpointRunner(ctx))
		assert.Equals(t, int64(0), volumeLimit(t, dm))
	})

	t.Run("is the fallback from a Mountpoint Runner with no valid label", func(t *testing.T) {
		dm := limitDM(t, runningMountpointRunnerPod("mountpoint-runner"))
		dm.SetFallbackVolumeLimit(2)
		assert.NoError(t, dm.DiscoverMountpointRunner(ctx))
		assert.Equals(t, int64(2), volumeLimit(t, dm))
	})

	t.Run("is the fallback right away with no Mountpoint Runner", func(t *testing.T) {
		dm := limitDM(t)
		dm.SetFallbackVolumeLimit(4)
		start := time.Now()
		assert.Equals(t, int64(4), volumeLimit(t, dm))
		if took := time.Since(start); took > 5*time.Second {
			t.Fatalf("took %v, so it waited for a Mountpoint Runner", took)
		}
	})

	t.Run("is none with no Mountpoint Runner and no fallback", func(t *testing.T) {
		dm := limitDM(t)
		assert.Equals(t, int64(0), volumeLimit(t, dm))
	})

	t.Run("is the label of a running Mountpoint Runner that discovery hasn't found yet", func(t *testing.T) {
		dm := limitDM(t, withLimit(runningMountpointRunnerPod("mountpoint-runner"), "3"))
		dm.SetFallbackVolumeLimit(8)

		assert.Equals(t, int64(3), volumeLimit(t, dm))
		select {
		case <-dm.rediscoverCh:
		default:
			t.Fatal("VolumeLimit didn't ask StartCommDirWatch to look for the Mountpoint Runner")
		}
	})

	t.Run("is the fallback while more than one Mountpoint Runner runs", func(t *testing.T) {
		dm := limitDM(t, withLimit(runningMountpointRunnerPod("a"), "4"), withLimit(runningMountpointRunnerPod("b"), "32"))
		dm.SetFallbackVolumeLimit(2)
		assert.Equals(t, int64(2), volumeLimit(t, dm))
	})

	t.Run("fails when it can't tell whether a Mountpoint Runner runs", func(t *testing.T) {
		dm := limitDM(t)
		dm.SetFallbackVolumeLimit(4)
		dm.clientset.(*fake.Clientset).PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("API server unavailable")
		})

		_, err := dm.VolumeLimit(ctx)

		assert.Contains(t, err.Error(), "can't tell whether a Mountpoint Runner Pod runs on node test-node")
		// Kubelet never got a limit, so there's none it has.
		assert.Equals(t, true, dm.limit.advertisedAt.IsZero())
	})

	t.Run("follows the Mountpoint Runner as it comes and goes", func(t *testing.T) {
		dm := limitDM(t)
		dm.SetFallbackVolumeLimit(2)
		assert.Equals(t, int64(2), volumeLimit(t, dm))

		dm.setMountpointRunner(&mountpointRunnerPod{maxVolumes: 6})
		assert.Equals(t, int64(6), volumeLimit(t, dm))

		dm.setMountpointRunner(nil)
		assert.Equals(t, int64(2), volumeLimit(t, dm))
	})

	t.Run("logs a change once", func(t *testing.T) {
		dm := limitDM(t)
		logs := testutil.CaptureKlog(t)

		dm.VolumeLimit(ctx)
		dm.VolumeLimit(ctx)
		dm.setMountpointRunner(&mountpointRunnerPod{maxVolumes: 3})
		dm.VolumeLimit(ctx)
		dm.VolumeLimit(ctx)

		assert.Equals(t, 1, strings.Count(logs.String(), "advertising no volume limit for node test-node: no Mountpoint Runner Pod this node can use runs yet"))
		assert.Equals(t, 1, strings.Count(logs.String(), "advertising a volume limit of 3 for node test-node"))
	})

	t.Run("logs a new reason for the same limit", func(t *testing.T) {
		dm := limitDM(t)
		logs := testutil.CaptureKlog(t)

		dm.VolumeLimit(ctx)
		dm.setMountpointRunner(&mountpointRunnerPod{maxVolumes: 0})
		dm.VolumeLimit(ctx)

		assert.Contains(t, logs.String(), "advertising no volume limit for node test-node: its Mountpoint Runner Pod's "+MountpointRunnerMaxVolumesLabel+" label is 0")
	})
}

func TestWarnIfVolumeLimitStale(t *testing.T) {
	ctx := context.Background()
	const stale = "the volume limit kubelet has for node test-node is none, but its Mountpoint Runner Pod's is 4"

	t.Run("warns once when kubelet keeps a limit that no longer holds", func(t *testing.T) {
		dm := limitDM(t)
		dm.staleVolumeLimitWarnAfter = 0
		// Kubelet registered the node pod before its Mountpoint Runner ran, and never asks again.
		dm.VolumeLimit(ctx)
		dm.setMountpointRunner(&mountpointRunnerPod{maxVolumes: 4})
		logs := testutil.CaptureKlog(t)

		dm.warnIfVolumeLimitStale()
		assert.Contains(t, logs.String(), stale)
		assert.Contains(t, logs.String(), "kubectl delete pod -n "+mountpointRunnerNamespace+" -l app=s3-csi-node --field-selector spec.nodeName=test-node")

		warned := logs.Len()
		dm.warnIfVolumeLimitStale()
		assert.Equals(t, warned, logs.Len())
	})

	t.Run("warns when kubelet keeps a fallback the Mountpoint Runner's limit differs from", func(t *testing.T) {
		dm := limitDM(t)
		dm.SetFallbackVolumeLimit(2)
		dm.staleVolumeLimitWarnAfter = 0
		dm.VolumeLimit(ctx)
		dm.setMountpointRunner(&mountpointRunnerPod{maxVolumes: 4})
		logs := testutil.CaptureKlog(t)

		dm.warnIfVolumeLimitStale()

		assert.Contains(t, logs.String(), "the volume limit kubelet has for node test-node is 2, but its Mountpoint Runner Pod's is 4")
	})

	t.Run("warns again when the same limit goes stale again after kubelet caught up", func(t *testing.T) {
		dm := limitDM(t)
		dm.staleVolumeLimitWarnAfter = 0
		dm.VolumeLimit(ctx)
		dm.setMountpointRunner(&mountpointRunnerPod{maxVolumes: 4})
		dm.warnIfVolumeLimitStale()
		// Kubelet catches up, then reads no limit from a replacement Mountpoint Runner labeled 0, then the Mountpoint Runner labeled 4 is back.
		dm.VolumeLimit(ctx)
		dm.setMountpointRunner(&mountpointRunnerPod{maxVolumes: 0})
		dm.VolumeLimit(ctx)
		dm.setMountpointRunner(&mountpointRunnerPod{maxVolumes: 4})
		logs := testutil.CaptureKlog(t)

		dm.warnIfVolumeLimitStale()

		assert.Contains(t, logs.String(), stale)
	})

	t.Run("doesn't warn while kubelet re-reads the limit", func(t *testing.T) {
		dm := limitDM(t)
		dm.staleVolumeLimitWarnAfter = time.Minute
		dm.VolumeLimit(ctx)
		dm.setMountpointRunner(&mountpointRunnerPod{maxVolumes: 4})
		logs := testutil.CaptureKlog(t)

		// Kubelet asked less than staleVolumeLimitWarnAfter ago.
		dm.warnIfVolumeLimitStale()
		// Kubelet has the current limit, however long ago it asked.
		dm.VolumeLimit(ctx)
		dm.staleVolumeLimitWarnAfter = 0
		dm.warnIfVolumeLimitStale()

		assert.Equals(t, false, strings.Contains(logs.String(), "the volume limit kubelet has"))
	})

	t.Run("doesn't warn before kubelet first asks", func(t *testing.T) {
		dm := limitDM(t)
		dm.staleVolumeLimitWarnAfter = 0
		dm.setMountpointRunner(&mountpointRunnerPod{maxVolumes: 4})
		logs := testutil.CaptureKlog(t)

		dm.warnIfVolumeLimitStale()

		assert.Equals(t, false, strings.Contains(logs.String(), "the volume limit kubelet has"))
	})

	t.Run("doesn't warn while no Mountpoint Runner runs", func(t *testing.T) {
		dm := limitDM(t)
		dm.staleVolumeLimitWarnAfter = 0
		dm.setMountpointRunner(&mountpointRunnerPod{maxVolumes: 4})
		dm.VolumeLimit(ctx)
		dm.setMountpointRunner(nil)
		logs := testutil.CaptureKlog(t)

		dm.warnIfVolumeLimitStale()

		assert.Equals(t, false, strings.Contains(logs.String(), "the volume limit kubelet has"))
	})
}

func TestStaleCheckInterval(t *testing.T) {
	// Every second while a restarting Mountpoint Runner is back within its restart time, then less often.
	assert.Equals(t, commDirStaleCheckInterval, staleCheckInterval(0))
	assert.Equals(t, commDirStaleCheckInterval, staleCheckInterval(commDirFastStaleCheckWindow-time.Second))
	assert.Equals(t, commDirSlowStaleCheckInterval, staleCheckInterval(commDirFastStaleCheckWindow))
	assert.Equals(t, commDirSlowStaleCheckInterval, staleCheckInterval(time.Hour))
}

func TestMountWithNoMountpointRunnerLooksForOneRightAway(t *testing.T) {
	dm := limitDM(t)
	target := filepath.Join(dm.kubeletPath, "pods", "workload-uid", "volumes", "kubernetes.io~csi", "pv", "mount")

	err := dm.Mount(context.Background(), "bucket", target, credentialprovider.ProvideContext{VolumeID: "pv"},
		nil, mountpoint.ParseArgs(nil), "", nil)

	assert.Contains(t, err.Error(), "no usable Mountpoint Runner Pod on node test-node yet")
	select {
	case <-dm.rediscoverCh:
	default:
		t.Fatal("Mount didn't ask StartCommDirWatch to look for a Mountpoint Runner")
	}
}

// limitDM is a DaemonsetMounter on test-node, built as the driver builds it, whose API server holds objects.
func limitDM(t *testing.T, objects ...runtime.Object) *DaemonsetMounter {
	t.Helper()
	dm := NewDaemonsetMounter(fake.NewSimpleClientset(objects...), "test-node", mpmounter.NewWithMount(mountutils.NewFakeMounter(nil)),
		nil, nil, nil, nil, "", cluster.DefaultKubernetes)
	dm.kubeletPath = t.TempDir()
	return dm
}

// volumeLimit returns dm's volume limit, failing the test if VolumeLimit fails.
func volumeLimit(t *testing.T, dm *DaemonsetMounter) int64 {
	t.Helper()
	limit, err := dm.VolumeLimit(context.Background())
	assert.NoError(t, err)
	return limit
}

// withLimit sets the Mountpoint Runner Pod's MountpointRunnerMaxVolumesLabel.
func withLimit(pod *corev1.Pod, limit string) *corev1.Pod {
	pod.Labels[MountpointRunnerMaxVolumesLabel] = limit
	return pod
}
