package mounter_test

import (
	"path/filepath"
	"testing"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/credentialprovider"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/mounter"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint/mountoptions"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

// testVolumeHandle is the CSI volume handle the tests mount with. It differs from the PV name in the
// target path (testCtx.volumeID), so the tests fail if the code uses one where it should use the other.
const testVolumeHandle = "s3-csi-driver-handle"

// mountVolumeWithHandle is mountVolume with the given volume handle, where mountVolume uses the PV name.
func (testCtx *dmTestCtx) mountVolumeWithHandle(handle string) {
	mountRes := make(chan error, 1)
	go func() {
		mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, testCtx.targetPath(testCtx.podUID),
			credentialprovider.ProvideContext{WorkloadPodID: testCtx.podUID, VolumeID: handle},
			nil, mountpoint.ParseArgs(nil), "", nil)
	}()
	testCtx.receiveMountOptions()
	testCtx.mount.Mount("mountpoint-s3", mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID), "fuse", nil)
	assert.NoError(testCtx.t, <-mountRes)
}

// Unmount only releases a target of the volume the request names.
func TestUnmount_RejectsAnotherVolumeHandle(t *testing.T) {
	testCtx := setupDM(t)
	testCtx.mountVolumeWithHandle(testVolumeHandle)
	target := testCtx.targetPath(testCtx.podUID)

	cleanupCtx := credentialprovider.CleanupContext{PodID: testCtx.podUID, VolumeID: "another-volume-handle"}
	if err := testCtx.dm.Unmount(testCtx.ctx, target, cleanupCtx); err == nil {
		t.Fatal("want Unmount to fail for another volume handle")
	}
	assert.Equals(t, true, testCtx.isMounted(target))

	cleanupCtx.VolumeID = testVolumeHandle
	assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, target, cleanupCtx))
	assert.Equals(t, false, testCtx.isMounted(target))
}

// A V3 target whose source mount is gone (for example unmounted outside the driver) is mounted with no
// bind-mount references, like a V1 (systemd) mount. Unmount must still release it as the V3 target
// it tracks: check the volume handle, unmount the target, and clean up the volume's mount.
func TestUnmount_TrackedV3TargetWithoutSourceIsNotV1(t *testing.T) {
	t.Setenv("SUPPORT_LEGACY_SYSTEMD_MOUNTS", "true")
	testCtx := setupDM(t)
	testCtx.mountVolumeWithHandle(testVolumeHandle)
	target := testCtx.targetPath(testCtx.podUID)
	source := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
	uid := uint32(testCtx.ownerOf(filepath.Join(testCtx.commDir, mountoptions.VolumeKey(testCtx.volumeID)))[0])

	assert.NoError(t, testCtx.mount.Unmount(source))
	assert.Equals(t, true, testCtx.isMounted(target))
	// The target now looks like a V1 (systemd) mount: mounted, with no bind-mount references.
	refs, err := testCtx.mount.GetMountRefs(target)
	assert.NoError(t, err)
	assert.Equals(t, 0, len(refs))

	// The V3 path checks the volume handle; the V1 path would unmount the target.
	cleanupCtx := credentialprovider.CleanupContext{PodID: testCtx.podUID, VolumeID: "another-volume-handle"}
	if err := testCtx.dm.Unmount(testCtx.ctx, target, cleanupCtx); err == nil {
		t.Fatal("want Unmount to fail for another volume handle")
	}
	assert.Equals(t, true, testCtx.isMounted(target))

	cleanupCtx.VolumeID = testVolumeHandle
	assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, target, cleanupCtx))
	assert.Equals(t, false, testCtx.isMounted(target))
	assert.Equals(t, false, testCtx.dm.UIDInUseForTesting(uid))
}
