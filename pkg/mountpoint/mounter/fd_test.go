package mounter

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

func TestOpenFDSetsCloseOnExec(t *testing.T) {
	fd, err := openFD()
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		t.Skipf("needs access to %s: %v", dev, err)
	}
	assert.NoError(t, err)
	defer CloseFD(fd)

	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	assert.NoError(t, err)
	assert.Equals(t, unix.FD_CLOEXEC, flags&unix.FD_CLOEXEC)
}
