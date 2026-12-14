package mounter_test

import (
	"testing"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/credentialprovider"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

// Unmount only releases a target of the volume the request names.
func TestUnmount_RejectsAnotherVolumeHandle(t *testing.T) {
	testCtx := setupDM(t)
	testCtx.mountVolume()
	target := testCtx.targetPath(testCtx.podUID)

	cleanupCtx := credentialprovider.CleanupContext{PodID: testCtx.podUID, VolumeID: "another-volume-handle"}
	if err := testCtx.dm.Unmount(testCtx.ctx, target, cleanupCtx); err == nil {
		t.Fatal("want Unmount to fail for another volume handle")
	}
	assert.Equals(t, true, testCtx.isMounted(target))

	cleanupCtx.VolumeID = testCtx.volumeID
	assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, target, cleanupCtx))
	assert.Equals(t, false, testCtx.isMounted(target))
}
