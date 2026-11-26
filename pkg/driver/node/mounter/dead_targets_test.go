package mounter

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/credentialprovider"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint"
)

func TestDeadTargets(t *testing.T) {
	dir := t.TempDir()
	// Targets are <pv>/mount, as kubelet lays them out; the cleanup checks the <pv> directory.
	kept, gone := filepath.Join(dir, "pv-kept", "mount"), filepath.Join(dir, "pv-gone", "mount")
	file := filepath.Join(dir, "file")
	if err := os.MkdirAll(kept, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	// stat of a path under a regular file fails with ENOTDIR, not ENOENT.
	notDir := filepath.Join(file, "pv", "mount")

	var d deadTargets
	if !d.firstReport(kept) || d.firstReport(kept) {
		t.Fatal("want the first report of a target to be true and the second false")
	}
	if !d.firstReport(gone) || !d.firstReport(notDir) {
		t.Fatal("want a different target's first report to be true")
	}

	// The periodic cleanup drops only targets whose <pv> directory is gone (ENOENT); a stat error of
	// any other kind keeps the target.
	d.pruneMissing()
	if d.len() != 2 || d.firstReport(kept) || d.firstReport(notDir) {
		t.Fatalf("want %q and %q kept after pruning, have %d targets", kept, notDir, d.len())
	}

	// Once forgotten (unmounted, or no longer dead), a target is reported again if it dies again.
	d.forget(kept)
	d.forget(notDir)
	if d.len() != 0 || !d.firstReport(kept) {
		t.Fatal("want a forgotten target reported again")
	}
}

// TestDeadTargetsKeepsDeadMount checks a stat error other than ENOENT (here ENOTCONN) keeps the target.
func TestDeadTargetsKeepsDeadMount(t *testing.T) {
	d := deadTargets{stat: func(path string) (os.FileInfo, error) {
		return nil, &os.PathError{Op: "stat", Path: path, Err: syscall.ENOTCONN}
	}}
	d.firstReport("/dead")
	d.pruneMissing()
	if d.len() != 1 {
		t.Fatal("want a dead mount (ENOTCONN) kept")
	}
}

// TestDeadTargetsPruneStatsPVDir checks the cleanup stats kubelet's <pv> directory, never the target
// itself, which is a FUSE mount whose stat could block the periodic cleanup.
func TestDeadTargetsPruneStatsPVDir(t *testing.T) {
	const target = "/kubelet/pods/pod-a/volumes/kubernetes.io~csi/pv/mount"
	var statted []string
	d := deadTargets{stat: func(path string) (os.FileInfo, error) {
		statted = append(statted, path)
		return nil, nil
	}}
	d.firstReport(target)
	d.pruneMissing()
	if len(statted) != 1 || statted[0] != filepath.Dir(target) {
		t.Fatalf("want only %q statted, got %q", filepath.Dir(target), statted)
	}
}

func TestDeadTargetsConcurrent(t *testing.T) {
	// Many rounds, each releasing all callers at once, so a non-atomic first report would be caught.
	for round := 0; round < 100; round++ {
		var d deadTargets
		var wg sync.WaitGroup
		var firsts atomic.Int32
		start := make(chan struct{})
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if d.firstReport("/target") {
					firsts.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if n := firsts.Load(); n != 1 {
			t.Fatalf("round %d: want exactly one first report under concurrency, got %d", round, n)
		}
	}
}

// TestDeadTargetsBlockedPruneDoesNotBlockMount checks that a periodic cleanup stuck in os.Stat doesn't
// hold up Mount (which records a target) or Unmount (which forgets it).
func TestDeadTargetsBlockedPruneDoesNotBlockMount(t *testing.T) {
	kubeletPath := t.TempDir()
	dead := filepath.Join(kubeletPath, "pods", "pod-a", "volumes", "kubernetes.io~csi", "pv-prune", "mount")
	if err := os.MkdirAll(dead, 0o750); err != nil {
		t.Fatal(err)
	}
	dm, fakeMounter := newTestDMWithFakeMounter(kubeletPath, fakeMountInfoProvider(nil))
	fakeMounter.MountCheckErrors = map[string]error{dead: &os.PathError{Op: "open", Path: dead, Err: syscall.ENOTCONN}}
	mount := func() error {
		return dm.Mount(context.Background(), "test-bucket", dead,
			credentialprovider.ProvideContext{VolumeID: "pv-prune", WorkloadPodID: "pod-a"}, nil, mountpoint.Args{}, "", nil)
	}
	if err := mount(); status.Code(err) != codes.Aborted || dm.deadTargets.len() != 1 {
		t.Fatalf("want the first republish of a dead target to fail with Aborted and record it, got %v", err)
	}

	statStarted, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock) // a failed run must not leave the prune goroutine stuck
	var startOnce sync.Once
	dm.deadTargets.stat = func(string) (os.FileInfo, error) {
		startOnce.Do(func() { close(statStarted) })
		<-release
		return nil, nil
	}
	pruned := make(chan struct{})
	go func() {
		dm.deadTargets.pruneMissing()
		close(pruned)
	}()
	select {
	case <-statStarted:
	case <-pruned:
		t.Fatal("pruneMissing returned without a stat")
	case <-time.After(5 * time.Second):
		t.Fatal("pruneMissing never called stat")
	}

	done := make(chan error, 1)
	go func() {
		if err := mount(); err != nil {
			done <- fmt.Errorf("want the later republish to succeed, got %w", err)
			return
		}
		if err := dm.Unmount(context.Background(), dead, credentialprovider.CleanupContext{PodID: "pod-a", VolumeID: "pv-prune"}); err != nil {
			done <- fmt.Errorf("want Unmount to succeed, got %w", err)
			return
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Mount or Unmount blocked behind a stuck pruneMissing")
	}
	if n := dm.deadTargets.len(); n != 0 {
		t.Fatalf("want the unmounted target forgotten, have %d targets", n)
	}
	unblock()
	<-pruned
}
