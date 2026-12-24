package mounter

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	mpmounter "github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint/mounter"
	mount "k8s.io/mount-utils"
)

// removingFakeMounter removes the mount target on Unmount, simulating a
// concurrent removal of the source directory during unmounting.
type removingFakeMounter struct {
	*mount.FakeMounter
}

func (f *removingFakeMounter) Unmount(target string) error {
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	return f.FakeMounter.Unmount(target)
}

// notExistRefsMounter returns fs.ErrNotExist when listing mount references.
type notExistRefsMounter struct {
	mount.Interface
}

func (notExistRefsMounter) GetMountRefs(string) ([]string, error) {
	return nil, &os.PathError{Op: "GetMountRefs", Path: "source", Err: fs.ErrNotExist}
}

func TestUnmountAndRemoveMountpointSourceToleratesMissingSource(t *testing.T) {
	source := filepath.Join(t.TempDir(), "source")
	if err := os.MkdirAll(source, 0o750); err != nil {
		t.Fatal(err)
	}

	fakeMounter := &removingFakeMounter{FakeMounter: mount.NewFakeMounter(nil)}
	if err := fakeMounter.Mount("mountpoint-s3", source, "fuse", nil); err != nil {
		t.Fatal(err)
	}

	u := NewPodUnmounter("node", mpmounter.NewWithMount(fakeMounter), nil, nil)

	wasMountpoint, err := u.unmountAndRemoveMountpointSource(source)
	if err != nil {
		t.Fatalf("expected no error when source is removed concurrently, got: %v", err)
	}
	if !wasMountpoint {
		t.Fatal("expected source to be reported as a mountpoint")
	}
	if _, err := os.Stat(source); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("expected source to be removed, stat error: %v", err)
	}
}

func TestWaitUntilMountpointIsUnmountedToleratesMissingSource(t *testing.T) {
	source := filepath.Join(t.TempDir(), "missing")
	u := NewPodUnmounter("node", mpmounter.NewWithMount(mount.NewFakeMounter(nil)), nil, nil)

	if err := u.waitUntilMountpointIsUnmounted(source); err != nil {
		t.Fatalf("expected missing source to be treated as unmounted, got: %v", err)
	}

	// Errors other than fs.ErrNotExist must still be propagated.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := u.waitUntilMountpointIsUnmounted(filepath.Join(file, "child")); err == nil {
		t.Fatal("expected an error for a non-ErrNotExist failure")
	}
}

func TestWaitUntilMountpointIsUnusedToleratesMissingSource(t *testing.T) {
	u := NewPodUnmounter("node", mpmounter.NewWithMount(notExistRefsMounter{}), nil, nil)

	if err := u.waitUntilMountpointIsUnused("/missing"); err != nil {
		t.Fatalf("expected missing source to have no references, got: %v", err)
	}
}

var _ mount.Interface = notExistRefsMounter{}
