package mounter_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	mountutils "k8s.io/mount-utils"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/cluster"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/credentialprovider"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/mounter"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint"
	mpmounter "github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint/mounter"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint/mountoptions"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

// isMounted reports whether path is in the fake kernel mount table.
func (testCtx *dmTestCtx) isMounted(path string) bool {
	mounts, err := testCtx.mount.List()
	assert.NoError(testCtx.t, err)
	for _, mp := range mounts {
		if mp.Path == path {
			return true
		}
	}
	return false
}

// TestMount_DeadTargetLifecycle walks the "Mountpoint Runner Pod restarted under a live workload" case as it
// happens in production: the restart kills the shared source and the pod's bind mount alike, the
// periodic cleanup tears the dead source down and drops the mount map entry, kubelet's first republish
// of the dead target fails with Aborted naming the pod and later ones succeed, each logging a warning,
// and NodeUnpublishVolume then unmounts the dead target through the untracked path.
func TestMount_DeadTargetLifecycle(t *testing.T) {
	testCtx := setupDM(t)
	target := testCtx.targetPath(testCtx.podUID)
	source := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)

	// Absent target: a fresh mount goes all the way through.
	testCtx.mountVolume()
	uid := uint32(testCtx.ownerOf(filepath.Join(testCtx.commDir, mountoptions.VolumeKey(testCtx.volumeID)))[0])
	assert.Equals(t, true, testCtx.dm.UIDInUseForTesting(uid))

	provideCtx := credentialprovider.ProvideContext{WorkloadPodID: testCtx.podUID, VolumeID: testCtx.volumeID}
	volumeCtx := map[string]string{
		"csi.storage.k8s.io/pod.namespace": "team-a",
		"csi.storage.k8s.io/pod.name":      "trainer-0",
		"csi.storage.k8s.io/pod.uid":       testCtx.podUID,
	}

	// Healthy target: a republish (requiresRepublish) refreshes credentials and returns nil.
	err := testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, provideCtx, volumeCtx, mountpoint.ParseArgs(nil), "", nil)
	assert.NoError(t, err)

	// The Mountpoint Runner Pod restarts: every Mountpoint on the node exits, so the source and the target both
	// report ENOTCONN while staying in the mount table.
	testCtx.mount.MountCheckErrors = map[string]error{
		source: healthPathErr(syscall.ENOTCONN),
		target: healthPathErr(syscall.ENOTCONN),
	}

	// The periodic cleanup finds the dead source, unmounts it and forgets the mount.
	testCtx.dm.CleanupOrphans()
	assert.Equals(t, false, testCtx.isMounted(source))
	assert.Equals(t, false, testCtx.dm.UIDInUseForTesting(uid))
	assert.Equals(t, true, testCtx.isMounted(target)) // cleanup never touches workload targets

	// kubelet's first republish of the dead target fails with Aborted naming the pod (one FailedMount
	// event; the gRPC interceptor logs it, so Mount logs nothing of its own). Later ones succeed, so the
	// shared per-volume backoff isn't doubled on each, and each logs the warning exactly once.
	logs := testutil.CaptureKlog(t)
	err = testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, provideCtx, volumeCtx, mountpoint.ParseArgs(nil), "", nil)
	assert.Equals(t, codes.Aborted, status.Code(err))
	assertDeadTargetMessage(t, status.Convert(err).Message(), testCtx.volumeID, "team-a/trainer-0 ("+testCtx.podUID+")")
	assertNoDeadTargetWarning(t, logs.String())
	for i := 0; i < 3; i++ {
		logs.Reset()
		assert.NoError(t, testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, provideCtx, volumeCtx, mountpoint.ParseArgs(nil), "", nil))
		assertDeadTargetMessage(t, deadTargetWarning(t, logs.String()), testCtx.volumeID, "team-a/trainer-0 ("+testCtx.podUID+")")
	}
	// The republishes touched nothing: no new source, no UID taken, and the dead target is still
	// mounted, so a container restarting now fails closed instead of seeing an empty node directory.
	assert.Equals(t, true, testCtx.isMounted(target))
	for _, action := range testCtx.mount.GetLog() {
		if action.Action == mountutils.FakeActionUnmount && action.Target == target {
			t.Errorf("republish of a dead target unmounted it")
		}
	}
	assert.Equals(t, false, testCtx.isMounted(source))
	assert.Equals(t, false, testCtx.dm.UIDInUseForTesting(uid))

	// NodeUnpublishVolume on pod deletion: no map entry is left, so the untracked path must unmount the
	// dead target.
	cleanupCtx := credentialprovider.CleanupContext{PodID: testCtx.podUID, VolumeID: testCtx.volumeID}
	assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, target, cleanupCtx))
	testCtx.assertUnmounted(target)
	assert.Equals(t, false, testCtx.isMounted(target))

	// A kubelet retry of NodeUnpublishVolume after success is still a no-op success.
	assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, target, cleanupCtx))

	// Unmounting forgot the target: if the same path were dead again, it would be reported again.
	assert.Equals(t, 0, testCtx.dm.DeadTargetsForTesting())
}

// deadTargetLines returns the log lines that carry the dead-target message.
func deadTargetLines(logs string) []string {
	var found []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "Mountpoint has stopped") {
			found = append(found, line)
		}
	}
	return found
}

// warnOrErrLines returns the log lines at Warning or Error level.
func warnOrErrLines(logs string) []string {
	var found []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.HasPrefix(line, "W") || strings.HasPrefix(line, "E") {
			found = append(found, line)
		}
	}
	return found
}

// deadTargetWarning returns the dead-target warning Mount logged, failing the test unless it is the
// only Warning or Error line.
func deadTargetWarning(t *testing.T, logs string) string {
	t.Helper()
	found := warnOrErrLines(logs)
	if len(found) != 1 || !strings.HasPrefix(found[0], "W") || len(deadTargetLines(logs)) != 1 {
		t.Fatalf("want exactly one Warning/Error line, the dead-target warning, in logs:\n%s", logs)
	}
	return found[0]
}

// assertNoDeadTargetWarning fails the test if Mount logged anything at Warning or Error level: the first
// report is returned as an error, which the gRPC interceptor logs.
func assertNoDeadTargetWarning(t *testing.T, logs string) {
	t.Helper()
	if found := warnOrErrLines(logs); len(found) != 0 {
		t.Errorf("want no Warning/Error log line on the first report, got:\n%s", strings.Join(found, "\n"))
	}
}

// assertDeadTargetMessage checks the dead-target message: printable ASCII, the action first, then the
// volume and pod identity.
func assertDeadTargetMessage(t *testing.T, msg, pvName, pod string) {
	t.Helper()
	const action = "delete and recreate this pod to remount the volume"
	for _, want := range []string{action, "Volume " + pvName, "pod " + pod} {
		if !strings.Contains(msg, want) {
			t.Errorf("error message %q does not contain %q", msg, want)
		}
	}
	if a, v := strings.Index(msg, action), strings.Index(msg, pvName); a < 0 || v < 0 || a > v {
		t.Errorf("error message %q does not put the action before the identifiers", msg)
	}
	if strings.Contains(msg, "Likely cause") {
		t.Errorf("error message %q guesses the cause; the Event should carry only the action and identity", msg)
	}
	if strings.Contains(msg, "s3-csi-mountpoint-runner") {
		t.Errorf("error message %q names the Mountpoint Runner Pod, which is wrong for legacy V1/V2 targets", msg)
	}
	for _, r := range msg {
		if r > 0x7e || (r < 0x20 && r != '\t') {
			t.Errorf("error message %q is not printable ASCII (rune %q)", msg, r)
			break
		}
	}
}

// TestMount_DeadTargetPodIdentity checks the pod identity in the message for every combination of
// podInfoOnMount keys kubelet may send (podInfoOnMount off, or an older CSIDriver object, sends none).
func TestMount_DeadTargetPodIdentity(t *testing.T) {
	const volumeID = "pv-pod-info"
	tests := []struct {
		name      string
		volumeCtx map[string]string
		wantPod   string
	}{
		{"all pod info", map[string]string{
			"csi.storage.k8s.io/pod.namespace": "team-a", "csi.storage.k8s.io/pod.name": "trainer-0", "csi.storage.k8s.io/pod.uid": "pod-uid-789",
		}, "team-a/trainer-0 (pod-uid-789)"},
		{"namespace without name keeps the namespace", map[string]string{
			"csi.storage.k8s.io/pod.namespace": "team-a", "csi.storage.k8s.io/pod.uid": "pod-uid-789",
		}, "with UID pod-uid-789 in namespace team-a"},
		{"name without namespace keeps the name", map[string]string{
			"csi.storage.k8s.io/pod.name": "trainer-0", "csi.storage.k8s.io/pod.uid": "pod-uid-789",
		}, "trainer-0 (pod-uid-789)"},
		{"no pod info uses the workload pod UID", nil, "with UID pod-uid-789"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targetDir := filepath.Join(t.TempDir(), "pods", "pod-uid-789", "volumes", "kubernetes.io~csi", volumeID, "mount")
			assert.NoError(t, os.MkdirAll(targetDir, 0750))

			dm := newHealthDM(&fakeHealthMount{isMountPointErr: healthPathErr(syscall.ENOTCONN)})
			mount := func() error {
				return dm.Mount(context.Background(), "test-bucket", targetDir,
					credentialprovider.ProvideContext{VolumeID: "handle-1", WorkloadPodID: "pod-uid-789"},
					tt.volumeCtx, mountpoint.Args{}, "", nil)
			}

			err := mount()
			assert.Equals(t, codes.Aborted, status.Code(err))
			assertDeadTargetMessage(t, status.Convert(err).Message(), volumeID, tt.wantPod)

			logs := testutil.CaptureKlog(t) // after construction, which warns about CSI_NODE_IMAGE
			assert.NoError(t, mount())
			assertDeadTargetMessage(t, deadTargetWarning(t, logs.String()), volumeID, tt.wantPod)
		})
	}
}

// TestMount_UnknownTargetStateIsRetryable checks that a target whose health cannot be determined still
// fails with the plain retryable error (Internal at the gRPC boundary).
func TestMount_UnknownTargetStateIsRetryable(t *testing.T) {
	kubeletPath := t.TempDir()
	const volumeID = "pv-unknown-target"
	targetDir := filepath.Join(kubeletPath, "pods", "pod-uid-321", "volumes", "kubernetes.io~csi", volumeID, "mount")
	assert.NoError(t, os.MkdirAll(targetDir, 0750))

	dm := mounter.NewDaemonsetMounter(nil, "test-node",
		mpmounter.NewWithMount(&fakeHealthMount{isMountPointErr: healthPathErr(syscall.EINTR)}),
		nil, nil, nil, nil, "", cluster.DefaultKubernetes)
	err := dm.Mount(context.Background(), "test-bucket", targetDir,
		credentialprovider.ProvideContext{VolumeID: volumeID, WorkloadPodID: "pod-uid-321"},
		nil, mountpoint.Args{}, "", nil)

	if err == nil {
		t.Fatal("expected an error for an unknown target state")
	}
	assert.Equals(t, codes.Unknown, status.Code(err))
	if !strings.Contains(err.Error(), "will retry") {
		t.Errorf("error %q is not the retryable unknown-state error", err)
	}
}

// TestMount_DeadTargetForgotten checks the record of reported dead targets does not outlive them: Mount
// forgets a target once it is no longer dead, and the periodic cleanup forgets one whose <pv> directory is gone.
func TestMount_DeadTargetForgotten(t *testing.T) {
	mount := &fakeHealthMount{isMountPointErr: healthPathErr(syscall.ENOTCONN)}
	dm := newHealthDM(mount)
	newTarget := func(podUID string) string {
		target := filepath.Join(t.TempDir(), "pods", podUID, "volumes", "kubernetes.io~csi", "pv-forget", "mount")
		assert.NoError(t, os.MkdirAll(target, 0750))
		return target
	}
	mountTarget := func(target, podUID string) error {
		return dm.Mount(context.Background(), "test-bucket", target,
			credentialprovider.ProvideContext{VolumeID: "pv-forget", WorkloadPodID: podUID}, nil, mountpoint.Args{}, "", nil)
	}

	recovered, removed := newTarget("pod-a"), newTarget("pod-b")
	assert.Equals(t, codes.Aborted, status.Code(mountTarget(recovered, "pod-a")))
	assert.Equals(t, codes.Aborted, status.Code(mountTarget(removed, "pod-b")))
	assert.Equals(t, 2, dm.DeadTargetsForTesting())

	// The periodic cleanup forgets a target whose <pv> directory is gone, and keeps one whose directory still exists.
	assert.NoError(t, os.RemoveAll(filepath.Dir(removed)))
	dm.CleanupOrphans()
	assert.Equals(t, 1, dm.DeadTargetsForTesting())

	// Mount forgets a target that is no longer dead (here not a mount any more; without a Mountpoint Runner, the
	// mount itself then fails, which doesn't matter here).
	mount.isMountPointErr = nil
	if err := mountTarget(recovered, "pod-a"); status.Code(err) == codes.Aborted {
		t.Fatalf("a target that is no longer dead got the dead-target error: %v", err)
	}
	assert.Equals(t, 0, dm.DeadTargetsForTesting())
}

// TestMount_DeadTargetUnmountFails checks a dead target stays recorded as reported while NodeUnpublishVolume
// fails to unmount it, so a republish in between doesn't report it a second time. "untracked" is the usual
// case after a Mountpoint Runner restart: the periodic cleanup has already dropped the volume's mount map entry.
func TestMount_DeadTargetUnmountFails(t *testing.T) {
	for _, untracked := range []bool{false, true} {
		name := "tracked"
		if untracked {
			name = "untracked"
		}
		t.Run(name, func(t *testing.T) {
			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)
			source := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
			provideCtx := credentialprovider.ProvideContext{WorkloadPodID: testCtx.podUID, VolumeID: testCtx.volumeID}
			cleanupCtx := credentialprovider.CleanupContext{PodID: testCtx.podUID, VolumeID: testCtx.volumeID}
			mount := func() error {
				return testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, provideCtx, nil, mountpoint.ParseArgs(nil), "", nil)
			}

			testCtx.mountVolume()
			testCtx.mount.MountCheckErrors = map[string]error{target: healthPathErr(syscall.ENOTCONN)}
			if untracked {
				testCtx.mount.MountCheckErrors[source] = healthPathErr(syscall.ENOTCONN)
				testCtx.dm.CleanupOrphans() // tears down the dead source and drops the entry
			}
			assert.Equals(t, codes.Aborted, status.Code(mount()))

			// umount(8) fails with "target is busy" (EBUSY): the target stays mounted.
			testCtx.mount.UnmountFunc = func(path string) error {
				if path == target {
					return syscall.EBUSY
				}
				return nil
			}
			// Both paths return the error, so kubelet retries NodeUnpublishVolume: it can't see that the
			// target is still mounted itself.
			if err := testCtx.dm.Unmount(testCtx.ctx, target, cleanupCtx); err == nil {
				t.Fatal("want Unmount to fail while the target is busy")
			}
			assert.Equals(t, true, testCtx.isMounted(target))
			assert.Equals(t, 1, testCtx.dm.DeadTargetsForTesting())
			assert.NoError(t, mount()) // still reported once: no second Aborted

			testCtx.mount.UnmountFunc = nil
			assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, target, cleanupCtx))
			assert.Equals(t, false, testCtx.isMounted(target))
			assert.Equals(t, 0, testCtx.dm.DeadTargetsForTesting())
		})
	}
}

// TestUnmount_V1TargetCleansCredentials covers a pod still on a legacy V1 (systemd) mount after an upgrade
// to V3. NodeUnpublishVolume on pod deletion must remove the V1 credential files the V1 driver wrote for
// this pod and volume in the host plugin dir, and nothing else there, whatever state the target is in:
// a live V1 mount, a V1 mount whose Mountpoint has exited (statx fails with ENOTCONN, so it can't be told
// apart from a dead V3 target), or a plain directory (the node rebooted, so the V1 mount is gone).
func TestUnmount_V1TargetCleansCredentials(t *testing.T) {
	for _, tc := range []struct {
		name          string
		legacySystemd bool
		mounted       bool
		dead          bool
		wantCleaned   bool
	}{
		{name: "live V1 mount", legacySystemd: true, mounted: true, wantCleaned: true},
		{name: "dead V1 mount", legacySystemd: true, mounted: true, dead: true, wantCleaned: true},
		{name: "V1 target not mounted after a node reboot", legacySystemd: true, wantCleaned: true},
		{name: "dead target with legacy systemd support off", mounted: true, dead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.legacySystemd {
				t.Setenv("SUPPORT_LEGACY_SYSTEMD_MOUNTS", "true")
			}
			hostPluginDir := t.TempDir()
			t.Setenv("HOST_PLUGIN_DIR", hostPluginDir)

			podUID := "8c9f3a52-1d1e-4a3b-9a59-4e5f6a7b8c9d"
			otherPodUID := "0b1c2d3e-4f50-4617-8899-aabbccddeeff"
			// The V1 files are named after the CSI volume handle, which differs from the PV name in the target path.
			pvName := "s3-pv"
			volumeHandle := "s3-csi-driver-volume"
			// Resolve symlinks, as FakeMounter matches mount points by their resolved path.
			kubeletPath, err := filepath.EvalSymlinks(t.TempDir())
			assert.NoError(t, err)
			target := filepath.Join(kubeletPath, "pods", podUID, "volumes", "kubernetes.io~csi", pvName, "mount")
			assert.NoError(t, os.MkdirAll(target, 0750))

			// The V1 driver names its per-mount files "<pod UID>-<volume handle>-..." in the host plugin dir.
			// Driver-level web identity / EKS Pod Identity tokens are shared by every V1 mount on the node,
			// and another pod's files belong to a mount this unmount must not touch.
			ownFiles := []string{
				podUID + "-" + volumeHandle + "-s3-csi-config",
				podUID + "-" + volumeHandle + "-s3-csi-credentials",
				podUID + "-" + volumeHandle + ".token",
				podUID + "-" + volumeHandle + "-eks-pod-identity.token",
			}
			keptFiles := []string{
				"token",
				"eks-pod-identity-token",
				otherPodUID + "-" + volumeHandle + "-s3-csi-config",
				otherPodUID + "-" + volumeHandle + ".token",
			}
			for _, name := range append(slices.Clone(ownFiles), keptFiles...) {
				assert.NoError(t, os.WriteFile(filepath.Join(hostPluginDir, name), []byte("x"), 0600))
			}

			// A V1 mount is mounted straight at the target (no bind-mount source). A dead one fails every
			// check on the target with ENOTCONN until it is unmounted (the fake drops the error on Unmount,
			// as the kernel does once the dead mount is gone).
			var mounts []mountutils.MountPoint
			if tc.mounted {
				mounts = append(mounts, mountutils.MountPoint{Device: "mountpoint-s3", Path: target, Type: "fuse"})
			}
			fakeMounter := mountutils.NewFakeMounter(mounts)
			if tc.dead {
				fakeMounter.MountCheckErrors = map[string]error{target: healthPathErr(syscall.ENOTCONN)}
			}
			dm := mounter.NewDaemonsetMounter(nil, "", mpmounter.NewWithMount(fakeMounter), credentialprovider.New(nil, nil),
				nil, nil, nil, "", cluster.DefaultKubernetes)

			cleanupCtx := credentialprovider.CleanupContext{PodID: podUID, VolumeID: volumeHandle}
			assert.NoError(t, dm.Unmount(context.Background(), target, cleanupCtx))

			got, err := fakeMounter.List()
			assert.NoError(t, err)
			for _, mp := range got {
				if mp.Path == target {
					t.Fatalf("target %s is still mounted", target)
				}
			}
			for _, name := range ownFiles {
				_, err := os.Stat(filepath.Join(hostPluginDir, name))
				if cleaned := errors.Is(err, fs.ErrNotExist); cleaned != tc.wantCleaned {
					t.Errorf("%s: removed = %v, want %v (stat error: %v)", name, cleaned, tc.wantCleaned, err)
				}
			}
			for _, name := range keptFiles {
				if _, err := os.Stat(filepath.Join(hostPluginDir, name)); err != nil {
					t.Errorf("unmount removed %s, which it does not own: %v", name, err)
				}
			}

			// A kubelet retry after success is a no-op success.
			assert.NoError(t, dm.Unmount(context.Background(), target, cleanupCtx))
		})
	}
}
