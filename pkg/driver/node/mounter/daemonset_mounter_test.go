package mounter_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/klog/v2"
	mountutils "k8s.io/mount-utils"
	"k8s.io/utils/ptr"

	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/cluster"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/credentialprovider"
	mock_credentialprovider "github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/credentialprovider/mocks"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/envprovider"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/mounter"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/mounter/mountertest"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/volumecontext"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint"
	mpmounter "github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint/mounter"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint/mountoptions"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/testutil/assert"
)

const testK8sVersion = "v1.28.0"

type dmTestCtx struct {
	t   *testing.T
	ctx context.Context

	dm           *mounter.DaemonsetMounter
	client       *fake.Clientset
	mount        *mountutils.FakeMounter
	mountSyscall func(target string, opts mpmounter.MountOptions) (int, error)

	nodeName               string
	bucketName             string
	volumeID               string
	podUID                 string
	mountpointRunnerPodUID string
	kubeletPath            string
	commDir                string

	// ownership records every chown/chmod the mounter applied, keyed by path, so tests can assert
	// what the isolation logic did without needing root.
	ownershipMu sync.Mutex
	owners      map[string][2]int
	modes       map[string]fs.FileMode
}

// ownerOf returns the uid/gid the mounter applied to `path`.
func (testCtx *dmTestCtx) ownerOf(path string) [2]int {
	testCtx.ownershipMu.Lock()
	defer testCtx.ownershipMu.Unlock()
	return testCtx.owners[path]
}

// modeOf returns the mode the mounter applied to `path`.
func (testCtx *dmTestCtx) modeOf(path string) fs.FileMode {
	testCtx.ownershipMu.Lock()
	defer testCtx.ownershipMu.Unlock()
	return testCtx.modes[path]
}

// targetPath returns a valid kubelet-style target path that targetpath.Parse can parse.
// Format: <kubeletPath>/pods/<podUID>/volumes/kubernetes.io~csi/<volumeID>/mount
func (testCtx *dmTestCtx) targetPath(podUID string) string {
	return filepath.Join(testCtx.kubeletPath, "pods", podUID, "volumes", "kubernetes.io~csi", testCtx.volumeID, "mount")
}

func setupDM(t *testing.T) *dmTestCtx {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)

	t.Setenv("MOUNTPOINT_RUNNER_NAMESPACE", "kube-system")

	kubeletPath := t.TempDir()
	// Eval symlinks on `kubeletPath` as `mountutils.NewFakeMounter` also does that and we rely on
	// `mount.List()` to compare mount points and they need to be the same.
	parentDir, err := filepath.EvalSymlinks(filepath.Dir(kubeletPath))
	assert.NoError(t, err)
	kubeletPath = filepath.Join(parentDir, filepath.Base(kubeletPath))

	// Chdir to `kubeletPath` so `mountoptions.{Recv, Send}` can use relative paths to Unix sockets
	// to overcome `bind: invalid argument` (108 character limit, https://github.com/golang/go/issues/6895).
	t.Chdir(kubeletPath)

	bucketName := "test-bucket"
	podUID := uuid.New().String()
	volumeID := "s3-csi-driver-volume"
	nodeName := "test-node"
	mountpointRunnerPodUID := uuid.New().String()

	// No cache volume: only setupDMWithCache creates one, so every other test exercises the
	// caching-disabled path.
	commDir := filepath.Join(kubeletPath, "pods", mountpointRunnerPodUID, "volumes", "kubernetes.io~empty-dir", mounter.CommVolumeName)
	err = os.MkdirAll(commDir, 0750)
	assert.NoError(t, err)

	// Add s3-csi-mountpoint-runner label for commDir tests
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "s3-csi-mountpoint-runner-abcde",
			Namespace: "kube-system",
			UID:       types.UID(mountpointRunnerPodUID),
			Labels:    map[string]string{"app": "s3-csi-mountpoint-runner"},
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "s3-csi-mountpoint-runner-gpu", UID: "mountpoint-runner-ds-uid", Controller: ptr.To(true)},
			},
		},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
			Volumes: []corev1.Volume{{
				Name:         mounter.CommVolumeName,
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}
	client := fake.NewSimpleClientset(pod)
	fakeMounter := mountutils.NewFakeMounter(nil)

	testCtx := &dmTestCtx{
		t:                      t,
		ctx:                    ctx,
		client:                 client,
		mount:                  fakeMounter,
		nodeName:               nodeName,
		bucketName:             bucketName,
		volumeID:               volumeID,
		podUID:                 podUID,
		mountpointRunnerPodUID: mountpointRunnerPodUID,
		kubeletPath:            kubeletPath,
		commDir:                commDir,
		owners:                 map[string][2]int{},
		modes:                  map[string]fs.FileMode{},
	}

	mountSyscall := func(target string, opts mpmounter.MountOptions) (int, error) {
		if testCtx.mountSyscall != nil {
			return testCtx.mountSyscall(target, opts)
		}
		fakeMounter.Mount("mountpoint-s3", target, "fuse", nil)
		fd, err := syscall.Dup(int(mountertest.OpenDevNull(t).Fd()))
		assert.NoError(t, err)
		return fd, nil
	}

	t.Setenv("CONTAINER_KUBELET_PATH", kubeletPath)
	mockCtl := gomock.NewController(t)
	mockCredProvider := mock_credentialprovider.NewMockProviderInterface(mockCtl)
	mockCredProvider.EXPECT().Provide(gomock.Any(), gomock.Any()).
		Return(envprovider.Environment{}, credentialprovider.AuthenticationSourceDriver, nil).
		AnyTimes()
	mockCredProvider.EXPECT().Cleanup(gomock.Any()).Return(nil).AnyTimes()

	dm := mounter.NewDaemonsetMounter(client, nodeName, mpmounter.NewWithMount(fakeMounter), mockCredProvider, mountSyscall, func(source, target string) error {
		return fakeMounter.Mount(source, target, "bind", []string{"bind"})
	}, func() ([]mountutils.MountInfo, error) {
		// Return mount info entries matching what FakeMounter has registered.
		var infos []mountutils.MountInfo
		for _, mp := range fakeMounter.MountPoints {
			infos = append(infos, mountutils.MountInfo{MountPoint: mp.Path})
		}
		return infos, nil
	}, testK8sVersion, cluster.DefaultKubernetes)
	testCtx.dm = dm
	testCtx.installOwnershipRecorders()

	err = dm.DiscoverMountpointRunner(ctx)
	assert.NoError(t, err)

	return testCtx
}

// setupDMWithCache is setupDM with a Mountpoint Runner Pod that has a cache volume.
func setupDMWithCache(t *testing.T) *dmTestCtx {
	t.Helper()

	testCtx := setupDM(t)
	testCtx.setMountpointRunnerPodCacheVolume(&corev1.Volume{
		Name:         mounter.CacheVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	})
	return testCtx
}

// setMountpointRunnerPodCacheVolume sets the Mountpoint Runner Pod's cache volume, or removes it when nil, then
// re-runs discovery - the only thing that reads the pod's volumes, so without it the old value stands.
func (testCtx *dmTestCtx) setMountpointRunnerPodCacheVolume(volume *corev1.Volume) {
	testCtx.t.Helper()

	pods := testCtx.client.CoreV1().Pods("kube-system")
	list, err := pods.List(testCtx.ctx, metav1.ListOptions{})
	assert.NoError(testCtx.t, err)
	assert.Equals(testCtx.t, 1, len(list.Items))

	pod := &list.Items[0]
	var volumes []corev1.Volume
	for _, v := range pod.Spec.Volumes {
		if v.Name != mounter.CacheVolumeName {
			volumes = append(volumes, v)
		}
	}
	if volume != nil {
		volumes = append(volumes, *volume)
	}
	pod.Spec.Volumes = volumes

	_, err = pods.Update(testCtx.ctx, pod, metav1.UpdateOptions{})
	assert.NoError(testCtx.t, err)
	assert.NoError(testCtx.t, testCtx.dm.DiscoverMountpointRunner(testCtx.ctx))
}

// replaceMountpointRunnerPod replaces the Mountpoint Runner Pod with a new one, as a Mountpoint Runner rollout does, and returns
// the new pod's comm dir.
func (testCtx *dmTestCtx) replaceMountpointRunnerPod() string {
	testCtx.t.Helper()

	pods := testCtx.client.CoreV1().Pods("kube-system")
	old, err := pods.Get(testCtx.ctx, "s3-csi-mountpoint-runner-abcde", metav1.GetOptions{})
	assert.NoError(testCtx.t, err)
	assert.NoError(testCtx.t, pods.Delete(testCtx.ctx, old.Name, metav1.DeleteOptions{}))

	replacement := old.DeepCopy()
	replacement.Name, replacement.UID, replacement.ResourceVersion = "s3-csi-mountpoint-runner-fghij", types.UID(uuid.New().String()), ""
	_, err = pods.Create(testCtx.ctx, replacement, metav1.CreateOptions{})
	assert.NoError(testCtx.t, err)

	commDir := filepath.Join(testCtx.kubeletPath, "pods", string(replacement.UID), "volumes", "kubernetes.io~empty-dir", mounter.CommVolumeName)
	assert.NoError(testCtx.t, os.MkdirAll(commDir, 0750))
	return commDir
}

// mountAndServe runs Mount to completion for a workload pod, playing the Mountpoint Runner's part by
// receiving the options, and returns what the Mountpoint Runner got. Only usable with setupDM's default
// mountSyscall, which is what registers the source mount waitForMount polls for.
func (testCtx *dmTestCtx) mountAndServe(podUID string, volumeCtx map[string]string, mountOptions ...string) mountoptions.Options {
	testCtx.t.Helper()

	// Buffered: a failed assertion below exits that goroutine, and an unbuffered send would deadlock.
	mountRes := make(chan error, 1)
	go func() {
		mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, testCtx.targetPath(podUID), testCtx.driverProvideCtx(podUID),
			volumeCtx, mountpoint.ParseArgs(mountOptions), "", nil)
	}()

	got := testCtx.receiveMountOptions()
	assert.NoError(testCtx.t, <-mountRes)
	return got
}

// driverProvideCtx is the context a driver-authenticated workload pod mounts with. Two pods sharing
// one mount must agree on it, so a sharing test passes the same one to both.
func (testCtx *dmTestCtx) driverProvideCtx(podUID string) credentialprovider.ProvideContext {
	return credentialprovider.ProvideContext{
		WorkloadPodID:        podUID,
		VolumeID:             testCtx.volumeID,
		AuthenticationSource: "driver",
		ServiceAccountName:   "default",
		PodNamespace:         "default",
	}
}

// cacheArg returns the value of the `--cache` argument the Mountpoint Runner received, and whether it received one.
func cacheArg(options mountoptions.Options) (value string, present bool) {
	args := mountpoint.ParseArgs(options.Args)
	return args.Value(mountpoint.ArgCache)
}

// installOwnershipRecorders makes the mounter record chown/chmod instead of performing them, so
// tests exercise the per-mount ownership logic without running as root.
func (testCtx *dmTestCtx) installOwnershipRecorders() {
	testCtx.dm.ReplaceChownChmodForTesting(
		func(path string, uid, gid int) error {
			testCtx.ownershipMu.Lock()
			defer testCtx.ownershipMu.Unlock()
			testCtx.owners[path] = [2]int{uid, gid}
			return nil
		},
		func(path string, mode fs.FileMode) error {
			testCtx.ownershipMu.Lock()
			defer testCtx.ownershipMu.Unlock()
			testCtx.modes[path] = mode
			return nil
		},
	)
}

// useCredProvider rebuilds the mounter around `provider`, so a test can decide what provisioning
// credentials does. The rest of the wiring matches setupDM.
func (testCtx *dmTestCtx) useCredProvider(provider credentialprovider.ProviderInterface) {
	testCtx.dm = mounter.NewDaemonsetMounter(testCtx.client, testCtx.nodeName,
		mpmounter.NewWithMount(testCtx.mount), provider,
		func(target string, opts mpmounter.MountOptions) (int, error) {
			testCtx.mount.Mount("mountpoint-s3", target, "fuse", nil)
			fd, err := syscall.Dup(int(mountertest.OpenDevNull(testCtx.t).Fd()))
			assert.NoError(testCtx.t, err)
			return fd, nil
		},
		func(source, target string) error {
			return testCtx.mount.Mount(source, target, "bind", []string{"bind"})
		},
		func() ([]mountutils.MountInfo, error) {
			var infos []mountutils.MountInfo
			for _, mp := range testCtx.mount.MountPoints {
				infos = append(infos, mountutils.MountInfo{MountPoint: mp.Path})
			}
			return infos, nil
		}, testK8sVersion, cluster.DefaultKubernetes)
	testCtx.installOwnershipRecorders()
	assert.NoError(testCtx.t, testCtx.dm.DiscoverMountpointRunner(testCtx.ctx))
}

// mountVolume mounts the test volume and returns the options csi-node sent to the Mountpoint Runner, failing
// the test if the mount does not succeed.
func (testCtx *dmTestCtx) mountVolume() mountoptions.Options {
	mountRes := make(chan error, 1)
	go func() {
		mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, testCtx.targetPath(testCtx.podUID),
			credentialprovider.ProvideContext{
				WorkloadPodID: testCtx.podUID,
				VolumeID:      testCtx.volumeID,
			}, nil, mountpoint.ParseArgs(nil), "", nil)
	}()

	got := testCtx.receiveMountOptions()
	testCtx.mount.Mount("mountpoint-s3", mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID), "fuse", nil)
	assert.NoError(testCtx.t, <-mountRes)
	return got
}

// publishTwiceOverlapping publishes target twice the way kubelet retries a publish still waiting for Mountpoint:
// the retry reaches the volume's lock before the first publish finishes. It returns what each one returned.
func (testCtx *dmTestCtx) publishTwiceOverlapping(target string) (first, retry error) {
	t := testCtx.t
	t.Helper()
	publish := func(res chan<- error) {
		res <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, testCtx.driverProvideCtx(testCtx.podUID),
			nil, mountpoint.ParseArgs(nil), "", nil)
	}
	reached := func(signal chan<- struct{}) {
		select {
		case signal <- struct{}{}:
		default:
		}
	}
	waitFor := func(signal <-chan struct{}, res <-chan error, publisher string) {
		t.Helper()
		select {
		case <-signal:
		case err := <-res:
			t.Fatalf("%s returned early: %v", publisher, err)
		case <-testCtx.ctx.Done():
			t.Fatalf("%s did not get there", publisher)
		}
	}
	returned := func(res <-chan error) error {
		t.Helper()
		select {
		case err := <-res:
			return err
		case <-testCtx.ctx.Done():
			t.Fatal("publish did not return")
			return nil
		}
	}

	fuseMounted, retryAtLock := make(chan struct{}, 1), make(chan struct{}, 1)
	testCtx.mountSyscall = func(tgt string, opts mpmounter.MountOptions) (int, error) {
		testCtx.mount.Mount("mountpoint-s3", tgt, "fuse", nil)
		reached(fuseMounted)
		return syscall.Dup(int(mountertest.OpenDevNull(t).Fd()))
	}
	firstRes, retryRes := make(chan error, 1), make(chan error, 1)
	// Nothing listens on the mount socket until receiveMountOptions, so the first publish waits in
	// mountoptions.Send (dialWithRetry) while holding the volume's lock.
	go publish(firstRes)
	waitFor(fuseMounted, firstRes, "first publish")
	testCtx.dm.ReplaceBeforeVolumeLockForTesting(func() { reached(retryAtLock) })
	go publish(retryRes)
	waitFor(retryAtLock, retryRes, "retry")
	testCtx.receiveMountOptions()
	return returned(firstRes), returned(retryRes)
}

// mountsAt counts the mounts made at path.
func (testCtx *dmTestCtx) mountsAt(path string) int {
	mounts := 0
	for _, action := range testCtx.mount.GetLog() {
		if action.Action == mountutils.FakeActionMount && action.Target == path {
			mounts++
		}
	}
	return mounts
}

func TestDaemonsetMounter(t *testing.T) {
	t.Run("Mounting", func(t *testing.T) {
		t.Run("Correctly passes mount options", func(t *testing.T) {
			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)

			devNull := mountertest.OpenDevNull(t)
			testCtx.mountSyscall = func(target string, opts mpmounter.MountOptions) (int, error) {
				testCtx.mount.Mount("mountpoint-s3", target, "fuse", nil)
				fd, err := syscall.Dup(int(devNull.Fd()))
				assert.NoError(t, err)
				assert.Equals(t, true, opts.ReadOnly)
				return fd, nil
			}

			args := mountpoint.ParseArgs([]string{"--read-only", "--prefix=data/"})

			mountRes := make(chan error)
			go func() {
				err := testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, credentialprovider.ProvideContext{
					WorkloadPodID: testCtx.podUID,
					VolumeID:      testCtx.volumeID,
				}, nil, args, "", nil)
				if err != nil {
					log.Println("Mount failed", err)
				}
				mountRes <- err
			}()

			got := testCtx.receiveMountOptions()
			sourcePath := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
			testCtx.mount.Mount("mountpoint-s3", sourcePath, "fuse", nil)

			err := <-mountRes
			assert.NoError(t, err)

			// Dup, so this File does not become a second owner of the fd receiveMountOptions closes -
			// whichever owner is collected first closes an fd the other still believes it holds.
			fd, err := syscall.Dup(got.Fd)
			assert.NoError(t, err)
			mountertest.AssertSameFile(t, devNull, os.NewFile(uintptr(fd), "fd"))

			// Reset fd as they might be different in different ends.
			got.Fd = 0

			env := envprovider.Default()
			// The mount must carry the user-agent, built from the same inputs setupDM used.
			expectedUserAgent := "--user-agent-prefix=" + mounter.UserAgent(credentialprovider.AuthenticationSourceDriver, testK8sVersion, cluster.DefaultKubernetes)
			assert.Equals(t, mountoptions.Options{
				BucketName: testCtx.bucketName,
				// --uid and --gid carry the default, so the ownership the mount presents does not follow
				// the UID below that the process runs as.
				Args:     []string{"--gid=1000", "--prefix=data/", "--uid=1000", expectedUserAgent},
				Env:      env.List(),
				VolumeId: testCtx.volumeID,
				// The first mount on a fresh allocator takes the bottom of the range.
				Uid: mounter.UIDRangeStart,
				Gid: mounter.UIDRangeStart,
			}, got)
		})

		t.Run("Discards a credential directory left by an earlier mount", func(t *testing.T) {
			testCtx := setupDM(t)

			// A directory that outlived its map entry, so this mount is the entry's first attempt and has
			// nothing recorded to clean. Its contents belong to whoever mounted this PV before.
			credDir := filepath.Join(testCtx.commDir, mountoptions.VolumeKey(testCtx.volumeID))
			assert.NoError(t, os.MkdirAll(credDir, 0700))
			stale := filepath.Join(credDir, "token")
			assert.NoError(t, os.WriteFile(stale, []byte("an-earlier-mounts-token"), 0400))

			testCtx.mountVolume()

			// An earlier mount's credentials do not survive into this one.
			if _, err := os.Stat(stale); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("stale credential file still present: %v", err)
			}
		})

		t.Run("Keeps the uid and gid the caller asked for", func(t *testing.T) {
			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)

			// A gid the caller set directly, and one node.go derives from fsGroup, reach here the same way.
			args := mountpoint.ParseArgs([]string{"--uid=2000", "--gid=3000"})

			mountRes := make(chan error, 1)
			go func() {
				mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, credentialprovider.ProvideContext{
					WorkloadPodID: testCtx.podUID,
					VolumeID:      testCtx.volumeID,
				}, nil, args, "", nil)
			}()

			got := testCtx.receiveMountOptions()
			testCtx.mount.Mount("mountpoint-s3", mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID), "fuse", nil)
			assert.NoError(t, <-mountRes)

			assert.Equals(t, true, slices.Contains(got.Args, "--uid=2000"))
			assert.Equals(t, true, slices.Contains(got.Args, "--gid=3000"))

			// The process still runs as its own allocated UID, whatever ownership it reports.
			assert.Equals(t, uint32(mounter.UIDRangeStart), got.Uid)
		})

		t.Run("Does not duplicate mounts if target is already mounted and refreshes credentials", func(t *testing.T) {
			mockCtl := gomock.NewController(t)
			mockCredProvider := mock_credentialprovider.NewMockProviderInterface(mockCtl)

			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)

			// volumeID is the PV name extracted from target path — used as credential dir name
			expectedWritePath := filepath.Join(testCtx.commDir, mountoptions.VolumeKey(testCtx.volumeID))
			expectedEnvPath := filepath.Join("/comm", mountoptions.VolumeKey(testCtx.volumeID))

			// The fresh mount cleans before it provides, discarding anything an earlier mount left.
			mockCredProvider.EXPECT().Cleanup(gomock.Any()).Return(nil)

			mockCredProvider.EXPECT().Provide(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, provideCtx credentialprovider.ProvideContext) (envprovider.Environment, credentialprovider.AuthenticationSource, error) {
					assert.Equals(t, expectedWritePath, provideCtx.WritePath)
					assert.Equals(t, expectedEnvPath, provideCtx.EnvPath)
					assert.Equals(t, credentialprovider.MountKindDaemonset, provideCtx.MountKind)
					return envprovider.Environment{}, credentialprovider.AuthenticationSourceDriver, nil
				})

			// Replace DM with one using the custom mock credential provider
			testCtx.dm = mounter.NewDaemonsetMounter(testCtx.client, testCtx.nodeName,
				mpmounter.NewWithMount(testCtx.mount), mockCredProvider,
				func(tgt string, opts mpmounter.MountOptions) (int, error) {
					return 0, nil
				}, func(source, target string) error {
					return testCtx.mount.Mount(source, target, "bind", []string{"bind"})
				}, nil, "", cluster.DefaultKubernetes)
			testCtx.installOwnershipRecorders()
			err := testCtx.dm.DiscoverMountpointRunner(testCtx.ctx)
			assert.NoError(t, err)

			err = os.MkdirAll(target, 0755)
			assert.NoError(t, err)
			testCtx.mount.Mount("mountpoint-s3", target, "fuse", nil)

			mountSyscallCalled := false
			testCtx.mountSyscall = func(target string, opts mpmounter.MountOptions) (int, error) {
				mountSyscallCalled = true
				return 0, nil
			}

			err = testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, credentialprovider.ProvideContext{
				WorkloadPodID: testCtx.podUID,
				VolumeID:      testCtx.volumeID,
			}, nil, mountpoint.ParseArgs(nil), "", nil)
			assert.NoError(t, err)

			if mountSyscallCalled {
				t.Error("mountSyscall should not be called for already-mounted target")
			}
		})

		t.Run("Does not duplicate mounts if kubelet retries while the first mount waits for Mountpoint", func(t *testing.T) {
			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)

			first, retry := testCtx.publishTwiceOverlapping(target)

			assert.NoError(t, first)
			assert.NoError(t, retry)
			assert.Equals(t, 1, testCtx.mountsAt(target))
			assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, target, credentialprovider.CleanupContext{PodID: testCtx.podUID, VolumeID: testCtx.volumeID}))
			testCtx.assertUnmounted(mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID))
		})

		t.Run("Reports a dead target to a kubelet retry made while the first mount waits for Mountpoint", func(t *testing.T) {
			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)
			// The target reads dead once its directory exists, which only the first publish's bind creates, as when its
			// Mountpoint exits right after that bind; the source reads healthy, as once another pod's publish has remounted it.
			testCtx.mount.MountCheckErrors = map[string]error{target: healthPathErr(syscall.ENOTCONN)}

			first, retry := testCtx.publishTwiceOverlapping(target)

			assert.NoError(t, first)
			assert.Equals(t, codes.Aborted, status.Code(retry))
			assert.Equals(t, 1, testCtx.mountsAt(target))
			assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, target, credentialprovider.CleanupContext{PodID: testCtx.podUID, VolumeID: testCtx.volumeID}))
			testCtx.assertUnmounted(mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID))
		})

		t.Run("Counts a target once when it is bound again after losing its bind mount", func(t *testing.T) {
			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)
			testCtx.mountVolume()
			// The bind mount goes without the driver unmounting it, so the driver still counts the target.
			assert.NoError(t, testCtx.mount.Unmount(target))

			assert.NoError(t, testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target,
				credentialprovider.ProvideContext{WorkloadPodID: testCtx.podUID, VolumeID: testCtx.volumeID}, nil, mountpoint.ParseArgs(nil), "", nil))
			assert.Equals(t, true, testCtx.isMounted(target))

			// Counted once, so unpublishing the volume's only target unmounts the source.
			assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, target, credentialprovider.CleanupContext{PodID: testCtx.podUID, VolumeID: testCtx.volumeID}))
			testCtx.assertUnmounted(mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID))
		})

		t.Run("Credentials cleaned up on mount failure", func(t *testing.T) {
			mockCtl := gomock.NewController(t)
			mockCredProvider := mock_credentialprovider.NewMockProviderInterface(mockCtl)

			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)

			expectedWritePath := filepath.Join(testCtx.commDir, mountoptions.VolumeKey(testCtx.volumeID))
			expectedEnvPath := filepath.Join("/comm", mountoptions.VolumeKey(testCtx.volumeID))

			// The fresh mount cleans before it provides, discarding anything an earlier mount left.
			mockCredProvider.EXPECT().Cleanup(gomock.Any()).Return(nil)

			provideCall := mockCredProvider.EXPECT().Provide(gomock.Any(), gomock.Any()).
				DoAndReturn(func(_ context.Context, provideCtx credentialprovider.ProvideContext) (envprovider.Environment, credentialprovider.AuthenticationSource, error) {
					assert.Equals(t, expectedWritePath, provideCtx.WritePath)
					assert.Equals(t, expectedEnvPath, provideCtx.EnvPath)
					assert.Equals(t, credentialprovider.MountKindDaemonset, provideCtx.MountKind)
					return envprovider.Environment{}, credentialprovider.AuthenticationSourceDriver, nil
				})

			// The cleanup under test: the one that follows the failed mount.
			mockCredProvider.EXPECT().Cleanup(gomock.Any()).After(provideCall).
				DoAndReturn(func(cleanupCtx credentialprovider.CleanupContext) error {
					assert.Equals(t, expectedWritePath, cleanupCtx.WritePath)
					assert.Equals(t, credentialprovider.MountKindDaemonset, cleanupCtx.MountKind)
					return nil
				})

			// Replace DM with one using the custom mock credential provider
			mountErr := fmt.Errorf("simulated mount failure")
			testCtx.dm = mounter.NewDaemonsetMounter(testCtx.client, testCtx.nodeName,
				mpmounter.NewWithMount(testCtx.mount), mockCredProvider,
				func(tgt string, opts mpmounter.MountOptions) (int, error) {
					return 0, mountErr
				}, func(source, target string) error {
					return testCtx.mount.Mount(source, target, "bind", []string{"bind"})
				}, nil, "", cluster.DefaultKubernetes)
			testCtx.installOwnershipRecorders()
			err := testCtx.dm.DiscoverMountpointRunner(testCtx.ctx)
			assert.NoError(t, err)

			err = testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, credentialprovider.ProvideContext{
				WorkloadPodID: testCtx.podUID,
				VolumeID:      testCtx.volumeID,
			}, nil, mountpoint.ParseArgs(nil), "", nil)
			if err == nil {
				t.Fatal("mount should fail")
			}
			assert.Contains(t, err.Error(), "simulated mount failure")
		})

		t.Run("Unmounts source if the Mountpoint Runner does not receive mount options", func(t *testing.T) {
			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)

			// Create socket but don't listen so no one receives mount options.
			// mount_options.go Send -> dialWithRetry will retry until context deadline.
			sockPath := filepath.Join(testCtx.commDir, mounter.MountSockName)
			_, err := os.Create(sockPath)
			assert.NoError(t, err)

			shortCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			defer cancel()

			err = testCtx.dm.Mount(shortCtx, testCtx.bucketName, target, credentialprovider.ProvideContext{
				WorkloadPodID: testCtx.podUID,
				VolumeID:      testCtx.volumeID,
			}, nil, mountpoint.ParseArgs(nil), "", nil)
			if err == nil {
				t.Fatal("mount should fail if the Mountpoint Runner does not receive the mount options")
			}
			assert.Contains(t, err.Error(), "failed to send mount options")

			// In sharing mode, FUSE mount goes to source path, not target.
			// After failure, source should be unmounted and cleaned up (directory removed).
			sourcePath := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
			mounted, err := testCtx.dm.IsMountPoint(sourcePath)
			// ErrNotExist is expected: cleanupMount removes the source directory after unmounting.
			if err != nil && !os.IsNotExist(err) {
				t.Fatalf("unexpected error checking mount point: %v", err)
			}
			if mounted {
				t.Error("it should unmount source if the Mountpoint Runner does not receive the mount options")
			}
			testCtx.assertUnmounted(sourcePath)
		})

		t.Run("Unmounts source if Mountpoint fails to start with error file", func(t *testing.T) {
			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)

			// Skip fakeMounter's CheckMountpoint match (don't register as "mountpoint-s3")
			// but register the path in the mount table so unmountIfMounted can find it.
			testCtx.mountSyscall = func(tgt string, opts mpmounter.MountOptions) (int, error) {
				testCtx.mount.Mount("fuse-pending", tgt, "fuse", nil)
				fd, err := syscall.Dup(int(mountertest.OpenDevNull(t).Fd()))
				assert.NoError(t, err)
				return fd, nil
			}

			// Construct error file path
			mountId := testCtx.volumeID
			errFilePath := filepath.Join(testCtx.commDir, mounter.GetErrorFileName(mountId))

			mountRes := make(chan error)
			go func() {
				mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, credentialprovider.ProvideContext{
					WorkloadPodID: testCtx.podUID,
					VolumeID:      testCtx.volumeID,
				}, nil, mountpoint.ParseArgs(nil), "", nil)
			}()

			testCtx.receiveMountOptions()

			// Do not register mount - simulates Mountpoint receiving fd but fails to start serving.

			// Write error file to simulate Mountpoint crash
			mountError := "mount-s3 exited with code 1"
			err := os.WriteFile(errFilePath, []byte(mountError), 0644)
			assert.NoError(t, err)

			err = <-mountRes
			if err == nil {
				t.Fatal("mount should fail if Mountpoint fails to start")
			}
			assert.Contains(t, err.Error(), mountError)

			// Can't use IsMountpoint/CheckMountpoint (didn't register mount), so we
			// verify Unmount was called on source path via FakeMounter log.
			sourcePath := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
			testCtx.assertUnmounted(sourcePath)
		})
	})

	t.Run("Unmounting", func(t *testing.T) {
		t.Run("Removes mount from target", func(t *testing.T) {
			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)

			mountRes := make(chan error)
			go func() {
				err := testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, credentialprovider.ProvideContext{
					WorkloadPodID: testCtx.podUID,
					VolumeID:      testCtx.volumeID,
				}, nil, mountpoint.ParseArgs(nil), "", nil)
				if err != nil {
					log.Println("Mount failed", err)
				}
				mountRes <- err
			}()

			testCtx.receiveMountOptions()
			sourcePath := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
			testCtx.mount.Mount("mountpoint-s3", sourcePath, "fuse", nil)
			err := <-mountRes
			assert.NoError(t, err)

			mounted, err := testCtx.dm.IsMountPoint(target)
			assert.NoError(t, err)
			if !mounted {
				t.Fatal("target should be mounted after Mount")
			}

			uid := uint32(testCtx.ownerOf(filepath.Join(testCtx.commDir, mountoptions.VolumeKey(testCtx.volumeID)))[0])
			assert.Equals(t, true, testCtx.dm.UIDInUseForTesting(uid))

			err = testCtx.dm.Unmount(testCtx.ctx, target, credentialprovider.CleanupContext{
				PodID:    testCtx.podUID,
				VolumeID: testCtx.volumeID,
			})
			assert.NoError(t, err)

			mounted, err = testCtx.dm.IsMountPoint(target)
			assert.NoError(t, err)
			if mounted {
				t.Error("target should not be mounted after Unmount")
			}

			// The mount is gone, so its UID is available to the next one.
			assert.Equals(t, false, testCtx.dm.UIDInUseForTesting(uid))
		})

		t.Run("Keeps the UID and meta of a last consumer whose source fails to unmount", func(t *testing.T) {
			testCtx := setupDM(t)
			uid := testCtx.mountAndServe(testCtx.podUID, nil).Uid
			sourcePath := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
			testCtx.mount.UnmountFunc = func(path string) error {
				if path == sourcePath {
					return syscall.EBUSY
				}
				return nil
			}
			// rmdir of a busy mount point fails, but the fake's source is a plain directory: a file in it makes rmdir fail too.
			inUse := filepath.Join(sourcePath, "in-use")
			assert.NoError(t, os.WriteFile(inUse, nil, 0o600))

			assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, testCtx.targetPath(testCtx.podUID),
				credentialprovider.CleanupContext{PodID: testCtx.podUID, VolumeID: testCtx.volumeID}))
			// The source's Mountpoint may still be running as this UID, so no new mount may get it.
			assert.Equals(t, true, testCtx.dm.UIDInUseForTesting(uid))
			_, err := os.Stat(mounter.MetaFileName(testCtx.kubeletPath, testCtx.volumeID))
			assert.NoError(t, err)

			testCtx.dm.CleanupOrphans() // still busy
			assert.Equals(t, true, testCtx.dm.UIDInUseForTesting(uid))
			_, err = os.Stat(mounter.MetaFileName(testCtx.kubeletPath, testCtx.volumeID))
			assert.NoError(t, err)

			testCtx.mount.UnmountFunc = nil
			assert.NoError(t, os.Remove(inUse))
			testCtx.dm.CleanupOrphans()
			assert.Equals(t, false, testCtx.isMounted(sourcePath))
			assert.Equals(t, false, testCtx.dm.UIDInUseForTesting(uid))
			assert.FileNotExists(t, mounter.MetaFileName(testCtx.kubeletPath, testCtx.volumeID))
		})
	})

	t.Run("Comm dir lifecycle", func(t *testing.T) {
		t.Run("Discovery resolves the Mountpoint Runner Pod's comm directory", func(t *testing.T) {
			testCtx := setupDM(t)

			commDir := testCtx.dm.GetCommDir()
			assert.Equals(t, testCtx.commDir, commDir)

			// Also assert against literals to test accuracy of the comm dir path as well.
			assert.Equals(t, filepath.Join(testCtx.kubeletPath, "pods", testCtx.mountpointRunnerPodUID, "volumes", "kubernetes.io~empty-dir", "comm"), commDir)
		})

		t.Run("DiscoverMountpointRunner rejects invalid pod states", func(t *testing.T) {
			// DiscoverMountpointRunner -> tryDiscoverMountpointRunner should reject invalid pod states
			tests := []struct {
				name    string
				pods    []runtime.Object
				wantErr error
			}{
				{"no pods", nil, mounter.ErrNoRunningMountpointRunnerPod},
				{"non-running pod", []runtime.Object{
					mountpointRunnerPod("mountpoint-runner-pending", corev1.PodPending),
				}, mounter.ErrNoRunningMountpointRunnerPod},
				{"running pod being deleted", []runtime.Object{func() *corev1.Pod {
					pod := mountpointRunnerPod("mountpoint-runner-deleting", corev1.PodRunning)
					pod.DeletionTimestamp = &metav1.Time{Time: time.Now()}
					return pod
				}()}, mounter.ErrNoRunningMountpointRunnerPod},
			}

			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					t.Setenv("CONTAINER_KUBELET_PATH", t.TempDir())

					client := fake.NewSimpleClientset(tt.pods...)
					dm := mounter.NewDaemonsetMounter(client, "test-node", mpmounter.NewWithMount(mountutils.NewFakeMounter(nil)), nil, nil, nil, nil, "", cluster.DefaultKubernetes)

					ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
					defer cancel()

					err := dm.DiscoverMountpointRunner(ctx)
					t.Logf("%v", err)
					if err == nil {
						t.Fatal("expected error from DiscoverMountpointRunner")
					}
					assert.ErrorIs(t, err, tt.wantErr)
					assert.ErrorIs(t, err, mounter.ErrCommDirDiscoveryFailed)
				})
			}
		})

		t.Run("DiscoverMountpointRunner reads the Mountpoint Runner Pod's max-volumes-per-node label, or falls back without a valid one", func(t *testing.T) {
			for _, tt := range []struct {
				label string
				want  int64
			}{{"5", 5}, {"0", 0}, {"", 2}, {"-1", 2}, {"x", 2}} {
				t.Run(tt.label, func(t *testing.T) {
					t.Setenv("CONTAINER_KUBELET_PATH", t.TempDir())
					pod := mountpointRunnerPod("mountpoint-runner-aaa", corev1.PodRunning)
					if tt.label != "" {
						pod.Labels[mounter.MountpointRunnerMaxVolumesLabel] = tt.label
					}
					dm := mounter.NewDaemonsetMounter(fake.NewSimpleClientset(pod), "test-node", mpmounter.NewWithMount(mountutils.NewFakeMounter(nil)), nil, nil, nil, nil, "", cluster.DefaultKubernetes)

					ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
					defer cancel()

					dm.SetFallbackVolumeLimit(2)
					assert.NoError(t, dm.DiscoverMountpointRunner(ctx))
					got, err := dm.VolumeLimit(ctx)
					assert.NoError(t, err)
					assert.Equals(t, tt.want, got)
				})
			}
		})

		t.Run("StartCommDirWatch stops on channel close", func(t *testing.T) {
			testCtx := setupDM(t)

			stopCh := make(chan struct{})
			done := make(chan struct{})
			go func() {
				testCtx.dm.StartCommDirWatch(stopCh)
				close(done)
			}()

			close(stopCh)

			select {
			case <-done:
			case <-time.After(1 * time.Second):
				t.Fatal("StartCommDirWatch did not stop after stopCh was closed")
			}
		})

		t.Run("Mount fails fast when commDir not discovered", func(t *testing.T) {
			testCtx := setupDM(t)
			target := testCtx.targetPath(testCtx.podUID)

			// Create a fresh DM which has not discovered the Mountpoint Runner Pod (setupDM called dm.DiscoverMountpointRunner(ctx))
			// and has no StartCommDirWatch process to populate it.
			mountSyscallCalled := false
			testCtx.dm = mounter.NewDaemonsetMounter(
				testCtx.client, testCtx.nodeName,
				mpmounter.NewWithMount(testCtx.mount),
				nil,
				func(target string, opts mpmounter.MountOptions) (int, error) {
					mountSyscallCalled = true
					return 0, nil
				},
				nil,
				nil,
				"",
				cluster.DefaultKubernetes,
			)
			testCtx.installOwnershipRecorders()

			err := testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, credentialprovider.ProvideContext{
				WorkloadPodID: testCtx.podUID,
				VolumeID:      testCtx.volumeID,
			}, nil, mountpoint.ParseArgs(nil), "", nil)
			if err == nil {
				t.Fatal("expected error when the Mountpoint Runner Pod is not discovered")
			}
			assert.Contains(t, err.Error(), "no usable Mountpoint Runner Pod on node")
			if mountSyscallCalled {
				t.Error("mountSyscall should not be called when the Mountpoint Runner Pod is not available")
			}
		})

		t.Run("Mount nils commDir on staleness (socket not found)", func(t *testing.T) {
			testCtx := setupDM(t)
			target := testCtx.targetPath("pod-timeout")

			testCtx.mountSyscall = func(tgt string, opts mpmounter.MountOptions) (int, error) {
				testCtx.mount.Mount("mountpoint-s3", tgt, "fuse", nil)
				fd, err := syscall.Dup(int(mountertest.OpenDevNull(t).Fd()))
				assert.NoError(t, err)
				return fd, nil
			}

			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			defer cancel()

			// No receiveMountOptions (socket does not exist). Send -> dialWithRetry will retry
			// until context timeout (DeadlineExceeded) which should nil the Mountpoint Runner Pod on staleness
			err := testCtx.dm.Mount(ctx, testCtx.bucketName, target, credentialprovider.ProvideContext{
				WorkloadPodID: "pod-timeout",
				VolumeID:      testCtx.volumeID,
			}, nil, mountpoint.ParseArgs(nil), "", nil)
			if err == nil {
				t.Fatal("expected error on send timeout")
			}
			assert.Contains(t, err.Error(), "failed to send mount options")
			// The hint names the Mountpoint Runner Pod the mount used, though it was just cleared.
			assert.Contains(t, err.Error(), "Logs: `kubectl logs s3-csi-mountpoint-runner-abcde -c mountpoint-runner")
			if strings.Contains(err.Error(), "<mountpoint-runner-pod>") {
				t.Errorf("hint has a placeholder instead of the Mountpoint Runner Pod: %q", err.Error())
			}

			// Verify the Mountpoint Runner Pod was nilled by the staleness detection
			assert.Equals(t, "", testCtx.dm.GetCommDir())
		})

		t.Run("A mount that fails to reach the old Mountpoint Runner does not forget the Mountpoint Runner found while it waited", func(t *testing.T) {
			for _, testCase := range []struct {
				name        string
				replacesPod bool
			}{
				{"when a new Mountpoint Runner Pod replaced the old one", true},
				{"when the same Mountpoint Runner Pod was found again", false},
			} {
				t.Run(testCase.name, func(t *testing.T) {
					testCtx := setupDM(t)
					wantCommDir := testCtx.commDir

					// While this mount waits on the old socket, the watcher rediscovers.
					testCtx.mountSyscall = func(tgt string, opts mpmounter.MountOptions) (int, error) {
						if testCase.replacesPod {
							wantCommDir = testCtx.replaceMountpointRunnerPod()
						}
						assert.NoError(t, testCtx.dm.DiscoverMountpointRunner(testCtx.ctx))
						testCtx.mount.Mount("mountpoint-s3", tgt, "fuse", nil)
						return syscall.Dup(int(mountertest.OpenDevNull(t).Fd()))
					}
					ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
					defer cancel()

					err := testCtx.dm.Mount(ctx, testCtx.bucketName, testCtx.targetPath(testCtx.podUID),
						testCtx.driverProvideCtx(testCtx.podUID), nil, mountpoint.ParseArgs(nil), "", nil)
					assert.ErrorIs(t, err, context.DeadlineExceeded)

					assert.Equals(t, wantCommDir, testCtx.dm.GetCommDir())
				})
			}
		})

		t.Run("Cancelled context does not cause stale commDir", func(t *testing.T) {
			// Kubelet cancels NodePublishVolume when workload pod deleted mid-mount. If
			// it incorrectly nils the Mountpoint Runner Pod, all subsequent mounts fail with "Mountpoint Runner Pod
			// not available" until the watcher re-discovers.
			testCtx := setupDM(t)
			target := testCtx.targetPath("pod-cancel")

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			testCtx.mountSyscall = func(tgt string, opts mpmounter.MountOptions) (int, error) {
				testCtx.mount.Mount("mountpoint-s3", tgt, "fuse", nil)
				fd, err := syscall.Dup(int(mountertest.OpenDevNull(t).Fd()))
				assert.NoError(t, err)
				cancel()
				return fd, nil
			}

			err := testCtx.dm.Mount(ctx, testCtx.bucketName, target, credentialprovider.ProvideContext{
				WorkloadPodID: "pod-cancel",
				VolumeID:      testCtx.volumeID,
			}, nil, mountpoint.ParseArgs(nil), "", nil)
			if err == nil {
				t.Fatal("expected error on cancelled context")
			}
			errMsg := err.Error()
			if !strings.Contains(errMsg, "failed to send mount options") && !strings.Contains(errMsg, "context canceled") {
				t.Fatalf("expected error containing \"failed to send mount options\" or \"context canceled\", got: %q", errMsg)
			}

			// Verify the Mountpoint Runner Pod was NOT nilled by the cancelled context
			assert.Equals(t, testCtx.commDir, testCtx.dm.GetCommDir())
		})
	})
}

func TestDaemonsetMounter_PathOwnership(t *testing.T) {
	t.Run("Keeps the shared comm directory and socket root-owned", func(t *testing.T) {
		testCtx := setupDM(t)
		testCtx.mountVolume()

		// Root-owned and not writable by any Mountpoint, so none can plant a file for a later mount.
		assert.Equals(t, [2]int{0, 0}, testCtx.ownerOf(testCtx.commDir))
		assert.Equals(t, fs.FileMode(0711), testCtx.modeOf(testCtx.commDir))

		sock := filepath.Join(testCtx.commDir, mounter.MountSockName)
		assert.Equals(t, [2]int{0, 0}, testCtx.ownerOf(sock))
		assert.Equals(t, fs.FileMode(0600), testCtx.modeOf(sock))
	})

	t.Run("Mounts and unmounts a PV whose name is the longest Kubernetes allows", func(t *testing.T) {
		testCtx := setupDM(t)
		// 253 bytes: the PV name plus ".meta.json.tmp" or ".error" would exceed NAME_MAX (255).
		testCtx.volumeID = strings.Repeat("a", 253)
		target := testCtx.targetPath(testCtx.podUID)
		testCtx.mountVolume()

		metaPath := mounter.MetaFileName(testCtx.kubeletPath, testCtx.volumeID)
		_, err := os.Stat(metaPath)
		assert.NoError(t, err)
		credDir := filepath.Join(testCtx.commDir, mountoptions.VolumeKey(testCtx.volumeID))
		uid := uint32(testCtx.ownerOf(credDir)[0])
		assert.Equals(t, true, testCtx.dm.UIDInUseForTesting(uid))

		assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, target, credentialprovider.CleanupContext{
			PodID:    testCtx.podUID,
			VolumeID: testCtx.volumeID,
		}))
		// Everything the mount created is gone, so nothing stays in the mount map holding the UID.
		_, err = os.Stat(metaPath)
		assert.Equals(t, true, os.IsNotExist(err))
		_, err = os.Stat(credDir)
		assert.Equals(t, true, os.IsNotExist(err))
		assert.Equals(t, false, testCtx.dm.UIDInUseForTesting(uid))
	})

	t.Run("A PV named mount.sock does not take over the mount socket", func(t *testing.T) {
		testCtx := setupDM(t)
		testCtx.volumeID = mounter.MountSockName
		testCtx.mountVolume()

		sock := filepath.Join(testCtx.commDir, mounter.MountSockName)
		assert.Equals(t, [2]int{0, 0}, testCtx.ownerOf(sock))
		assert.Equals(t, fs.FileMode(0600), testCtx.modeOf(sock))
	})

	t.Run("Keeps one UID across retries of a failed mount", func(t *testing.T) {
		testCtx := setupDM(t)

		// A failure that leaves the map entry behind, so every retry finds a UID already on it.
		// WriteMeta fails because a file sits where its directory belongs.
		metaDir := filepath.Dir(mounter.MetaFileName(testCtx.kubeletPath, testCtx.volumeID))
		assert.NoError(t, os.MkdirAll(filepath.Dir(metaDir), 0750))
		assert.NoError(t, os.WriteFile(metaDir, nil, 0600))

		for range 3 {
			err := testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, testCtx.targetPath(testCtx.podUID),
				credentialprovider.ProvideContext{
					WorkloadPodID: testCtx.podUID,
					VolumeID:      testCtx.volumeID,
				}, nil, mountpoint.ParseArgs(nil), "", nil)
			assert.Equals(t, true, err != nil)
		}

		// One UID in total: a retry that allocated again would have taken the next in the range.
		assert.Equals(t, true, testCtx.dm.UIDInUseForTesting(mounter.UIDRangeStart))
		assert.Equals(t, false, testCtx.dm.UIDInUseForTesting(mounter.UIDRangeStart+1))
	})

	t.Run("Gives the UID back when credential provisioning fails", func(t *testing.T) {
		testCtx := setupDM(t)

		failing := mock_credentialprovider.NewMockProviderInterface(gomock.NewController(t))
		failing.EXPECT().Provide(gomock.Any(), gomock.Any()).
			Return(nil, credentialprovider.AuthenticationSourceUnspecified, fmt.Errorf("simulated credential failure")).AnyTimes()
		failing.EXPECT().Cleanup(gomock.Any()).Return(nil).AnyTimes()
		testCtx.useCredProvider(failing)

		err := testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, testCtx.targetPath(testCtx.podUID),
			credentialprovider.ProvideContext{
				WorkloadPodID: testCtx.podUID,
				VolumeID:      testCtx.volumeID,
			}, nil, mountpoint.ParseArgs(nil), "", nil)
		assert.Equals(t, true, err != nil)

		// A mount that never came up keeps nothing: no meta file, and its UID back in the pool.
		assert.FileNotExists(t, mounter.MetaFileName(testCtx.kubeletPath, testCtx.volumeID))
		assert.Equals(t, false, testCtx.dm.UIDInUseForTesting(mounter.UIDRangeStart))
	})

	t.Run("Keeps a serving mount whose credential refresh fails", func(t *testing.T) {
		testCtx := setupDM(t)

		// Succeeds for the mount, fails for the refresh that follows it.
		refreshFails := mock_credentialprovider.NewMockProviderInterface(gomock.NewController(t))
		mounted := false
		refreshFails.EXPECT().Provide(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, _ credentialprovider.ProvideContext) (envprovider.Environment, credentialprovider.AuthenticationSource, error) {
				if !mounted {
					mounted = true
					return envprovider.Environment{}, credentialprovider.AuthenticationSourceDriver, nil
				}
				return nil, credentialprovider.AuthenticationSourceUnspecified, fmt.Errorf("simulated refresh failure")
			}).AnyTimes()
		refreshFails.EXPECT().Cleanup(gomock.Any()).Return(nil).AnyTimes()
		testCtx.useCredProvider(refreshFails)

		testCtx.mountVolume()

		err := testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, testCtx.targetPath(testCtx.podUID),
			credentialprovider.ProvideContext{
				WorkloadPodID: testCtx.podUID,
				VolumeID:      testCtx.volumeID,
			}, nil, mountpoint.ParseArgs(nil), "", nil)
		assert.Equals(t, true, err != nil)

		// A mount still serving its consumers keeps its records.
		_, statErr := os.Stat(mounter.MetaFileName(testCtx.kubeletPath, testCtx.volumeID))
		assert.NoError(t, statErr)
		assert.Equals(t, true, testCtx.dm.UIDInUseForTesting(mounter.UIDRangeStart))
	})

	t.Run("Hands the credential directory to the mount's own UID", func(t *testing.T) {
		testCtx := setupDM(t)

		// The UID the credential provider is told to hand its files to.
		var gotProvideUid uint32
		recordsUid := mock_credentialprovider.NewMockProviderInterface(gomock.NewController(t))
		recordsUid.EXPECT().Provide(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, provideCtx credentialprovider.ProvideContext) (envprovider.Environment, credentialprovider.AuthenticationSource, error) {
				gotProvideUid = provideCtx.Uid
				return envprovider.Environment{}, credentialprovider.AuthenticationSourceDriver, nil
			})
		recordsUid.EXPECT().Cleanup(gomock.Any()).Return(nil).AnyTimes()
		testCtx.useCredProvider(recordsUid)

		got := testCtx.mountVolume()

		// Mountpoint runs as got.Uid, so anything it cannot read means the mount cannot authenticate.
		uid := int(got.Uid)
		assert.Equals(t, got.Uid, got.Gid)
		if uid < mounter.UIDRangeStart || uid > mounter.UIDRangeEnd {
			t.Fatalf("expected an allocated UID in [%d, %d], got %d", mounter.UIDRangeStart, mounter.UIDRangeEnd, uid)
		}

		credDir := filepath.Join(testCtx.commDir, mountoptions.VolumeKey(testCtx.volumeID))
		assert.Equals(t, [2]int{uid, uid}, testCtx.ownerOf(credDir))
		assert.Equals(t, credentialprovider.IsolatedCredentialDirPerm, testCtx.modeOf(credDir))

		// The files inside are owned as they are written, by the credential provider.
		assert.Equals(t, got.Uid, gotProvideUid)
	})
}

func TestDaemonsetMounter_ProcessSharing(t *testing.T) {
	t.Run("Second pod shares existing mount without new FUSE mount", func(t *testing.T) {
		testCtx := setupDM(t)
		target1 := testCtx.targetPath("pod-a-uid")
		target2 := testCtx.targetPath("pod-b-uid")

		fuseMountCount := 0
		testCtx.mountSyscall = func(tgt string, opts mpmounter.MountOptions) (int, error) {
			fuseMountCount++
			testCtx.mount.Mount("mountpoint-s3", tgt, "fuse", nil)
			fd, err := syscall.Dup(int(mountertest.OpenDevNull(t).Fd()))
			assert.NoError(t, err)
			return fd, nil
		}

		// Mount first pod
		mountRes := make(chan error)
		go func() {
			mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target1,
				testCtx.driverProvideCtx("pod-a-uid"), nil, mountpoint.ParseArgs(nil), "", nil)
		}()

		// Receive and complete the first mount
		testCtx.receiveMountOptions()
		sourcePath := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
		testCtx.mount.Mount("mountpoint-s3", sourcePath, "fuse", nil)

		err := <-mountRes
		assert.NoError(t, err)
		assert.Equals(t, 1, fuseMountCount)

		// Mount second pod — same volume, same params → should share via bind mount
		err = testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target2,
			testCtx.driverProvideCtx("pod-b-uid"), nil, mountpoint.ParseArgs(nil), "", nil)
		assert.NoError(t, err)

		// FUSE mount should NOT have been called again — only bind mount
		assert.Equals(t, 1, fuseMountCount)
	})

	t.Run("Second pod rejected with different service account (pod auth) without overwriting credentials", func(t *testing.T) {
		mockCtl := gomock.NewController(t)
		mockCredProvider := mock_credentialprovider.NewMockProviderInterface(mockCtl)

		testCtx := setupDM(t)
		target1 := testCtx.targetPath("pod-a-uid")
		target2 := testCtx.targetPath("pod-b-uid")
		// Pod-level mounts read the pod's service account for its IAM role.
		for _, name := range []string{"sa-a", "sa-b"} {
			_, err := testCtx.client.CoreV1().ServiceAccounts("default").Create(testCtx.ctx,
				&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}}, metav1.CreateOptions{})
			assert.NoError(t, err)
		}

		// Expect Provide to be called exactly once (for the first pod only).
		// The second pod should be rejected BEFORE provideCredentials is reached.
		mockCredProvider.EXPECT().Provide(gomock.Any(), gomock.Any()).
			Return(envprovider.Environment{}, credentialprovider.AuthenticationSourceDriver, nil).
			Times(1)
		mockCredProvider.EXPECT().Cleanup(gomock.Any()).Return(nil).AnyTimes()

		testCtx.mountSyscall = func(tgt string, opts mpmounter.MountOptions) (int, error) {
			testCtx.mount.Mount("mountpoint-s3", tgt, "fuse", nil)
			fd, err := syscall.Dup(int(mountertest.OpenDevNull(t).Fd()))
			assert.NoError(t, err)
			return fd, nil
		}

		// Replace DM with one using the strict mock
		testCtx.dm = mounter.NewDaemonsetMounter(testCtx.client, testCtx.nodeName,
			mpmounter.NewWithMount(testCtx.mount), mockCredProvider,
			testCtx.mountSyscall, func(source, target string) error {
				return testCtx.mount.Mount(source, target, "bind", []string{"bind"})
			}, nil, "", cluster.DefaultKubernetes)
		testCtx.installOwnershipRecorders()
		err := testCtx.dm.DiscoverMountpointRunner(testCtx.ctx)
		assert.NoError(t, err)

		// Mount first pod with sa-a using pod auth
		mountRes := make(chan error)
		go func() {
			mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target1, credentialprovider.ProvideContext{
				WorkloadPodID:        "pod-a-uid",
				VolumeID:             testCtx.volumeID,
				AuthenticationSource: "pod",
				ServiceAccountName:   "sa-a",
				PodNamespace:         "default",
			}, nil, mountpoint.ParseArgs(nil), "", nil)
		}()

		testCtx.receiveMountOptions()
		sourcePath := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
		testCtx.mount.Mount("mountpoint-s3", sourcePath, "fuse", nil)

		err = <-mountRes
		assert.NoError(t, err)

		// Second pod with sa-b — should be rejected because pod auth enforces SA match.
		// Provide must NOT be called again (gomock Times(1) will fail if it is).
		err = testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target2, credentialprovider.ProvideContext{
			WorkloadPodID:        "pod-b-uid",
			VolumeID:             testCtx.volumeID,
			AuthenticationSource: "pod",
			ServiceAccountName:   "sa-b",
			PodNamespace:         "default",
		}, nil, mountpoint.ParseArgs(nil), "", nil)
		if err == nil {
			t.Fatal("expected error for mismatched service account with pod auth")
		}
		assert.Contains(t, err.Error(), "serviceAccountName mismatch")
	})

	t.Run("Second pod with different service account allowed with driver auth", func(t *testing.T) {
		testCtx := setupDM(t)
		target1 := testCtx.targetPath("pod-a-uid")
		target2 := testCtx.targetPath("pod-b-uid")

		fuseMountCount := 0
		testCtx.mountSyscall = func(tgt string, opts mpmounter.MountOptions) (int, error) {
			fuseMountCount++
			testCtx.mount.Mount("mountpoint-s3", tgt, "fuse", nil)
			fd, err := syscall.Dup(int(mountertest.OpenDevNull(t).Fd()))
			assert.NoError(t, err)
			return fd, nil
		}

		// Mount first pod with sa-a using driver auth
		mountRes := make(chan error)
		go func() {
			mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target1, credentialprovider.ProvideContext{
				WorkloadPodID:        "pod-a-uid",
				VolumeID:             testCtx.volumeID,
				AuthenticationSource: "driver",
				ServiceAccountName:   "sa-a",
				PodNamespace:         "default",
			}, nil, mountpoint.ParseArgs(nil), "", nil)
		}()

		testCtx.receiveMountOptions()
		sourcePath := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
		testCtx.mount.Mount("mountpoint-s3", sourcePath, "fuse", nil)

		err := <-mountRes
		assert.NoError(t, err)

		// Second pod with sa-b — should SUCCEED because driver auth doesn't enforce SA match
		err = testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target2, credentialprovider.ProvideContext{
			WorkloadPodID:        "pod-b-uid",
			VolumeID:             testCtx.volumeID,
			AuthenticationSource: "driver",
			ServiceAccountName:   "sa-b",
			PodNamespace:         "default",
		}, nil, mountpoint.ParseArgs(nil), "", nil)
		assert.NoError(t, err)

		// Only 1 FUSE mount — second pod shared via bind mount
		assert.Equals(t, 1, fuseMountCount)
	})

	t.Run("Unmount last consumer resets entry, next mount with diff params succeeds", func(t *testing.T) {
		testCtx := setupDM(t)
		target1 := testCtx.targetPath("pod-a-uid")
		target2 := testCtx.targetPath("pod-b-uid")

		testCtx.mountSyscall = func(tgt string, opts mpmounter.MountOptions) (int, error) {
			testCtx.mount.Mount("mountpoint-s3", tgt, "fuse", nil)
			fd, err := syscall.Dup(int(mountertest.OpenDevNull(t).Fd()))
			assert.NoError(t, err)
			return fd, nil
		}

		// Mount with sa-a
		mountRes := make(chan error)
		go func() {
			mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target1, credentialprovider.ProvideContext{
				WorkloadPodID:        "pod-a-uid",
				VolumeID:             testCtx.volumeID,
				AuthenticationSource: "driver",
				ServiceAccountName:   "sa-a",
				PodNamespace:         "default",
			}, nil, mountpoint.ParseArgs(nil), "", nil)
		}()

		testCtx.receiveMountOptions()
		sourcePath := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
		testCtx.mount.Mount("mountpoint-s3", sourcePath, "fuse", nil)

		err := <-mountRes
		assert.NoError(t, err)

		// Unmount the only consumer
		err = testCtx.dm.Unmount(testCtx.ctx, target1, credentialprovider.CleanupContext{
			VolumeID: testCtx.volumeID,
			PodID:    "pod-a-uid",
		})
		assert.NoError(t, err)

		// Now mount with sa-b — should succeed because entry was reset
		go func() {
			mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target2, credentialprovider.ProvideContext{
				WorkloadPodID:        "pod-b-uid",
				VolumeID:             testCtx.volumeID,
				AuthenticationSource: "driver",
				ServiceAccountName:   "sa-b",
				PodNamespace:         "default",
			}, nil, mountpoint.ParseArgs(nil), "", nil)
		}()

		testCtx.receiveMountOptions()
		testCtx.mount.Mount("mountpoint-s3", sourcePath, "fuse", nil)

		err = <-mountRes
		assert.NoError(t, err)
	})

	t.Run("Concurrent mounts same volume same params no race", func(t *testing.T) {
		testCtx := setupDM(t)

		fuseMountCount := 0
		testCtx.mountSyscall = func(tgt string, opts mpmounter.MountOptions) (int, error) {
			fuseMountCount++
			testCtx.mount.Mount("mountpoint-s3", tgt, "fuse", nil)
			fd, err := syscall.Dup(int(mountertest.OpenDevNull(t).Fd()))
			assert.NoError(t, err)
			return fd, nil
		}

		// First mount to establish the source
		target1 := testCtx.targetPath("pod-first")
		mountRes := make(chan error)
		go func() {
			mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target1,
				testCtx.driverProvideCtx("pod-first"), nil, mountpoint.ParseArgs(nil), "", nil)
		}()

		testCtx.receiveMountOptions()
		sourcePath := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
		testCtx.mount.Mount("mountpoint-s3", sourcePath, "fuse", nil)

		err := <-mountRes
		assert.NoError(t, err)

		// Now fire 5 concurrent mounts — all should share, no new FUSE mount
		var results [5]error
		var wg sync.WaitGroup
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				podUID := "pod-" + string(rune('a'+idx))
				target := testCtx.targetPath(podUID)
				results[idx] = testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target,
					testCtx.driverProvideCtx(podUID), nil, mountpoint.ParseArgs(nil), "", nil)
			}(i)
		}
		wg.Wait()

		for i, err := range results {
			if err != nil {
				t.Errorf("concurrent mount %d failed: %v", i, err)
			}
		}

		// Only 1 FUSE mount should have happened (the initial one)
		assert.Equals(t, 1, fuseMountCount)
	})
}

func TestDaemonsetMounter_Cache(t *testing.T) {
	cacheRequest := map[string]string{volumecontext.Cache: volumecontext.CacheEnabled}

	// mountWithoutServing runs a Mount that is expected to fail, so it does not play the
	// Mountpoint Runner's part; a request that reaches the socket would hang here rather than fail.
	mountWithoutServing := func(testCtx *dmTestCtx, ctx context.Context, podUID string, volumeCtx map[string]string) error {
		return testCtx.dm.Mount(ctx, testCtx.bucketName, testCtx.targetPath(podUID),
			credentialprovider.ProvideContext{WorkloadPodID: podUID, VolumeID: testCtx.volumeID},
			volumeCtx, mountpoint.ParseArgs(nil), "", nil)
	}

	// Accepting and rejecting a PV's request
	t.Run("A PV that asks for a cache sends the Mountpoint Runner a bare --cache", func(t *testing.T) {
		testCtx := setupDMWithCache(t)

		got := testCtx.mountAndServe("pod-a-uid", cacheRequest)

		value, present := cacheArg(got)
		assert.Equals(t, true, present)
		assert.Equals(t, "", value)
	})

	t.Run("A PV that asks for no cache gets none, even on a Mountpoint Runner that has one", func(t *testing.T) {
		testCtx := setupDMWithCache(t)

		got := testCtx.mountAndServe("pod-a-uid", nil)

		_, present := cacheArg(got)
		assert.Equals(t, false, present)
	})

	t.Run("Three v1 cache mount options leave one bare --cache", func(t *testing.T) {
		testCtx := setupDMWithCache(t)

		// Three, as Args.Set replaces a second one, so removing only one would still pass with two.
		got := testCtx.mountAndServe("pod-a-uid", nil, "cache /tmp/a", "cache /tmp/b", "cache /tmp/c")

		var caches []string
		for _, arg := range got.Args {
			if strings.HasPrefix(arg, mountpoint.ArgCache) {
				caches = append(caches, arg)
			}
		}
		assert.Equals(t, []string{mountpoint.ArgCache}, caches)
	})

	t.Run("A cache request on a Mountpoint Runner with no cache volume is rejected before anything is created", func(t *testing.T) {
		testCtx := setupDM(t)

		err := mountWithoutServing(testCtx, testCtx.ctx, "pod-rejected", cacheRequest)
		assert.Equals(t, codes.InvalidArgument, status.Code(err))

		assert.FileNotExists(t, mounter.MetaFileName(testCtx.kubeletPath, testCtx.volumeID))
		assert.FileNotExists(t, mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID))
		assert.Equals(t, false, testCtx.dm.UIDInUseForTesting(mounter.UIDRangeStart))
	})

	// v2 PVs
	t.Run("A v2 PV mounts on this node's cache, with its deprecated settings warned about once", func(t *testing.T) {
		disk := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
		memory := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}
		gp3 := corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
			Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To("gp3")},
		}}}

		for _, testCase := range []struct {
			name      string
			nodeCache corev1.VolumeSource
			volumeCtx map[string]string
			// wantWarnings holds a part of each warning s3-csi-node logs, in order.
			wantWarnings []string
		}{
			// Another cache type, medium or StorageClass, accepted with what differs named
			{
				name:      "an ephemeral PV mounts on a node disk cache",
				nodeCache: disk,
				volumeCtx: map[string]string{"cache": "ephemeral", "cacheEphemeralStorageClassName": "gp3"},
				wantWarnings: []string{
					`requests cache "ephemeral", but its cache type differs from this node's cache volume, which s3-csi-mountpoint-runner-gpu uses instead`,
					`sets the deprecated volume attributes ["cacheEphemeralStorageClassName"]`,
				},
			},
			{
				name:      "an emptyDir PV in memory mounts on a node disk cache",
				nodeCache: disk,
				volumeCtx: map[string]string{"cache": "emptyDir", "cacheEmptyDirMedium": "Memory"},
				wantWarnings: []string{
					`requests cache "emptyDir", but its emptyDir medium differs from this node's cache volume`,
					`sets the deprecated volume attributes ["cacheEmptyDirMedium"]`,
				},
			},
			{
				name:         "a disk emptyDir PV mounts on a node cache in memory",
				nodeCache:    memory,
				volumeCtx:    map[string]string{"cache": "emptyDir"},
				wantWarnings: []string{`requests cache "emptyDir", but its emptyDir medium differs from this node's cache volume`},
			},
			{
				name:      "an ephemeral PV of another StorageClass mounts on the node's ephemeral cache",
				nodeCache: gp3,
				volumeCtx: map[string]string{"cache": "ephemeral", "cacheEphemeralStorageClassName": "gp2", "cacheEphemeralStorageResourceRequest": "1Gi"},
				wantWarnings: []string{
					`requests cache "ephemeral", but its ephemeral StorageClass differs from this node's cache volume`,
					`sets the deprecated volume attributes ["cacheEphemeralStorageClassName" "cacheEphemeralStorageResourceRequest"]`,
				},
			},
			{
				name:         "a plain emptyDir PV on a node ephemeral cache is warned only about the cache type mismatch",
				nodeCache:    gp3,
				volumeCtx:    map[string]string{"cache": "emptyDir"},
				wantWarnings: []string{`requests cache "emptyDir", but its cache type differs from this node's cache volume`},
			},
			// The node's own cache type
			{
				name:         "a plain emptyDir PV on a node disk cache is still warned about",
				nodeCache:    disk,
				volumeCtx:    map[string]string{"cache": "emptyDir", "cacheEmptyDirMedium": ""},
				wantWarnings: []string{`sets the deprecated "cache" value "emptyDir". Set it to "enabled"`},
			},
			// Sizes
			{
				name:         "an emptyDir PV's v2 size is warned about and caps nothing",
				nodeCache:    disk,
				volumeCtx:    map[string]string{"cache": "emptyDir", "cacheEmptyDirSizeLimit": "2Gi"},
				wantWarnings: []string{`sets the deprecated volume attributes ["cacheEmptyDirSizeLimit"]`},
			},
			// Misc
			{
				name:         "a `cache: enabled` PV is warned about a v2 size it kept",
				nodeCache:    disk,
				volumeCtx:    map[string]string{"cache": "enabled", "cacheEmptyDirSizeLimit": "2Gi"},
				wantWarnings: []string{`sets the deprecated volume attributes ["cacheEmptyDirSizeLimit"]`},
			},
			{
				name:      "a v3 PV is not warned about",
				nodeCache: disk,
				volumeCtx: map[string]string{"cache": "enabled"},
			},
		} {
			t.Run(testCase.name, func(t *testing.T) {
				testCtx := setupDM(t)
				testCtx.setMountpointRunnerPodCacheVolume(&corev1.Volume{Name: mounter.CacheVolumeName, VolumeSource: testCase.nodeCache})
				logs := testutil.CaptureKlog(t)

				got := testCtx.mountAndServe("pod-a-uid", testCase.volumeCtx)
				gotArgs := mountpoint.ParseArgs(got.Args)
				assert.Equals(t, true, gotArgs.Has(mountpoint.ArgCache))
				assert.Equals(t, false, gotArgs.Has(mountpoint.ArgMaxCacheSize))

				klog.Flush()
				var warnings []string
				for _, line := range strings.Split(logs.String(), "\n") {
					if strings.HasPrefix(line, "W") && strings.Contains(line, "NodePublishVolume: volume s3-csi-driver-volume ") {
						warnings = append(warnings, line)
					}
				}
				if len(warnings) != len(testCase.wantWarnings) {
					t.Fatalf("expected %d warnings, got %d:\n%s", len(testCase.wantWarnings), len(warnings), strings.Join(warnings, "\n"))
				}
				for i, want := range testCase.wantWarnings {
					assert.Contains(t, warnings[i], want)
				}
			})
		}
	})

	t.Run("A v2 PV's own max-cache-size reaches the Mountpoint Runner, over its v2 size", func(t *testing.T) {
		testCtx := setupDMWithCache(t)

		got := testCtx.mountAndServe("pod-a-uid", map[string]string{"cache": "emptyDir", "cacheEmptyDirSizeLimit": "2Gi"}, "max-cache-size 1945")

		gotArgs := mountpoint.ParseArgs(got.Args)
		maxCacheSize, _ := gotArgs.Value(mountpoint.ArgMaxCacheSize)
		assert.Equals(t, "1945", maxCacheSize)
	})

	t.Run("Warns once per new target, not on republishes", func(t *testing.T) {
		testCtx := setupDMWithCache(t)
		logs := testutil.CaptureKlog(t)
		// The deprecated mount option with a v2 size, so the option's and the attributes' warnings both fire.
		volumeCtx := map[string]string{"cacheEmptyDirSizeLimit": "2Gi"}
		const mountOption = "cache /tmp/customer-path"

		testCtx.mountAndServe("pod-a-uid", volumeCtx, mountOption)
		// A republish, then a pod joining the mount: two new targets to one republish, so the counts tell them apart.
		for _, podUID := range []string{"pod-a-uid", "pod-b-uid"} {
			assert.NoError(t, testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, testCtx.targetPath(podUID),
				testCtx.driverProvideCtx(podUID), volumeCtx, mountpoint.ParseArgs([]string{mountOption}), "", nil))
		}

		klog.Flush()
		assert.Equals(t, 2, strings.Count(logs.String(), "deprecated `cache` mount option"))
		assert.Equals(t, 2, strings.Count(logs.String(), "sets the deprecated volume attributes"))
	})

	// Rediscovery
	t.Run("Staleness drops the Mountpoint Runner's cache volume with the comm dir, and next discovery replaces it", func(t *testing.T) {
		// DiscoverMountpointRunner is called to discover the comm dir and the cache volume.
		testCtx := setupDMWithCache(t)

		// Nothing accepts on the socket, so mountoptions.Send fails, and the driver drops the
		// discovered Mountpoint Runner Pod (dm.mountpointRunner.Store(nil)).
		staleCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		err := mountWithoutServing(testCtx, staleCtx, "pod-stale", cacheRequest)
		if err == nil {
			t.Fatal("expected the send to fail so the Mountpoint Runner Pod is dropped")
		}
		assert.Contains(t, err.Error(), "failed to send mount options")

		// A cache request now reports the missing Mountpoint Runner rather than reading the dropped cache volume.
		err = mountWithoutServing(testCtx, testCtx.ctx, "pod-while-stale", cacheRequest)
		assert.Contains(t, err.Error(), "no usable Mountpoint Runner Pod on node")

		// Simulate the Mountpoint Runner Pod is back + rerun discovery, but has no cache volume;
		// PV accepted above (reached Send before) is now rejected.
		testCtx.setMountpointRunnerPodCacheVolume(nil)

		err = mountWithoutServing(testCtx, testCtx.ctx, "pod-after-rediscovery", cacheRequest)
		assert.Equals(t, codes.InvalidArgument, status.Code(err))
	})
}

func (testCtx *dmTestCtx) receiveMountOptions() mountoptions.Options {
	testCtx.t.Helper()
	sockPath := filepath.Join(testCtx.commDir, mounter.MountSockName)
	options, err := mountoptions.Recv(testCtx.ctx, sockPath)
	assert.NoError(testCtx.t, err)
	// Recv takes ownership of a real fd over SCM_RIGHTS, which otherwise stays open for the whole
	// test binary. Closed here so every caller is covered.
	received := os.NewFile(uintptr(options.Fd), "fuse-fd")
	testCtx.t.Cleanup(func() { received.Close() })
	return options
}

func (testCtx *dmTestCtx) assertUnmounted(target string) {
	testCtx.t.Helper()
	for _, action := range testCtx.mount.GetLog() {
		if action.Action == mountutils.FakeActionUnmount && action.Target == target {
			return
		}
	}
	testCtx.t.Errorf("expected Unmount to be called on %s, FakeMounter log: %v", target, testCtx.mount.GetLog())
}

func mountpointRunnerPod(name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "kube-system",
			UID:    types.UID(uuid.New().String()),
			Labels: map[string]string{"app": "s3-csi-mountpoint-runner"},
		},
		Spec:   corev1.PodSpec{NodeName: "test-node"},
		Status: corev1.PodStatus{Phase: phase},
	}
}

// --- IsSourceHealthy health-state tests ---
//
// IsSourceHealthy wraps CheckMountpoint -> IsHealthyMountpoint (bounded by ctx),
// so these tests exercise that whole chain and assert the tri-state result:
//   (true, nil)  = healthy
//   (false, nil) = definitely dead
//   (false, err) = UNKNOWN (callers MUST NOT treat as dead)

// mountpointDevice is the device name CheckMountpoint expects (mpmounter's fsName).
const mountpointDevice = "mountpoint-s3"

// fakeHealthMount is a minimal mountutils.Interface stub that lets tests control
// what IsMountPoint and List return. Only these two methods are used by
// CheckMountpoint; any other call would panic (embedded nil interface), which is
// the intended guard.
type fakeHealthMount struct {
	mountutils.Interface

	isMountPoint    bool
	isMountPointErr error
	listResult      []mountutils.MountPoint
	listErr         error
}

func (f *fakeHealthMount) IsMountPoint(_ string) (bool, error) {
	return f.isMountPoint, f.isMountPointErr
}

func (f *fakeHealthMount) List() ([]mountutils.MountPoint, error) {
	return f.listResult, f.listErr
}

// healthPathErr wraps an errno the way filesystem calls do (*os.PathError), which
// is what mount-utils' IsCorruptedMnt expects to unwrap.
func healthPathErr(errno syscall.Errno) error {
	return &os.PathError{Op: "open", Path: "/some/source", Err: errno}
}

// newHealthDM builds a DaemonsetMounter wired only with the given mount interface;
// IsSourceHealthy touches nothing else.
func newHealthDM(mount mountutils.Interface) *mounter.DaemonsetMounter {
	return mounter.NewDaemonsetMounter(nil, "", mpmounter.NewWithMount(mount), nil, nil, nil, nil, "", cluster.DefaultKubernetes)
}

// healthSource returns a real, existing directory when exists is true (so statx
// and os.Open succeed), or a path guaranteed not to exist otherwise.
func healthSource(t *testing.T, exists bool) string {
	t.Helper()
	dir := t.TempDir()
	if exists {
		return dir
	}
	return filepath.Join(dir, "does-not-exist")
}

func TestIsSourceHealthy_States(t *testing.T) {
	tests := []struct {
		name   string
		exists bool // whether the source path exists on disk (drives statx/os.Open)
		fake   *fakeHealthMount

		wantHealthy bool
		wantErr     bool // true => UNKNOWN
	}{
		{
			name:        "missing source is dead",
			exists:      false,
			fake:        &fakeHealthMount{},
			wantHealthy: false,
			wantErr:     false,
		},
		{
			name:        "not a mount is dead",
			exists:      true,
			fake:        &fakeHealthMount{isMountPoint: false},
			wantHealthy: false,
			wantErr:     false,
		},
		{
			name:        "ENOTCONN is dead",
			exists:      true,
			fake:        &fakeHealthMount{isMountPointErr: healthPathErr(syscall.ENOTCONN)},
			wantHealthy: false,
			wantErr:     false,
		},
		{
			name:        "EINTR is unknown",
			exists:      true,
			fake:        &fakeHealthMount{isMountPointErr: healthPathErr(syscall.EINTR)},
			wantHealthy: false,
			wantErr:     true,
		},
		{
			name:   "different device is dead",
			exists: true,
			fake: &fakeHealthMount{
				isMountPoint: true,
				listResult:   []mountutils.MountPoint{{Path: "TARGET", Device: "ext4"}},
			},
			wantHealthy: false,
			wantErr:     false,
		},
		{
			name: "List failure is unknown",
			// CheckMountpoint wraps the List error with %w, so it is no longer a
			// bare *os.PathError; IsCorruptedMnt can't classify it, and it is
			// (correctly) treated as UNKNOWN rather than dead.
			exists: true,
			fake: &fakeHealthMount{
				isMountPoint: true,
				listErr:      healthPathErr(syscall.EIO),
			},
			wantHealthy: false,
			wantErr:     true,
		},
		{
			name:   "live Mountpoint is healthy",
			exists: true,
			fake: &fakeHealthMount{
				isMountPoint: true,
				listResult:   []mountutils.MountPoint{{Path: "TARGET", Device: mountpointDevice}},
			},
			wantHealthy: true,
			wantErr:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := healthSource(t, tt.exists)
			// Fill in the real source path for list entries that reference it.
			for i := range tt.fake.listResult {
				if tt.fake.listResult[i].Path == "TARGET" {
					tt.fake.listResult[i].Path = source
				}
			}

			dm := newHealthDM(tt.fake)
			healthy, err := dm.IsSourceHealthy(context.Background(), source)

			assert.Equals(t, tt.wantHealthy, healthy)
			assert.Equals(t, tt.wantErr, err != nil)
		})
	}
}

// blockingMount blocks in IsMountPoint until released, so we can drive the
// ctx-timeout (UNKNOWN) branch of IsSourceHealthy deterministically.
type blockingMount struct {
	mountutils.Interface
	release chan struct{}
}

func (b *blockingMount) IsMountPoint(_ string) (bool, error) {
	<-b.release
	return true, nil
}

// List is reached only after the probe is released on cleanup; returning an
// empty table lets the background goroutine finish without a nil-interface panic.
func (b *blockingMount) List() ([]mountutils.MountPoint, error) {
	return nil, nil
}

func TestIsSourceHealthy_TimeoutIsUnknown(t *testing.T) {
	release := make(chan struct{})
	// Release the blocked probe on cleanup so the background goroutine (which
	// sends to a buffered channel) exits without leaking.
	t.Cleanup(func() { close(release) })

	dm := newHealthDM(&blockingMount{release: release})
	source := healthSource(t, true)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	healthy, err := dm.IsSourceHealthy(ctx, source)

	// A timed-out health check is UNKNOWN, not dead — must return an error.
	assert.Equals(t, false, healthy)
	assert.Equals(t, true, err != nil)
}

// --- CheckTargetState health-state tests ---
//
// CheckTargetState uses the same IsHealthyMountpoint probe as IsSourceHealthy, but the
// interpretation differs: ErrMountAbsent maps to (true, nil) rather than (false, nil),
// because a missing or not-yet-mounted target is the normal fresh-mount case.

func TestCheckTargetState_States(t *testing.T) {
	tests := []struct {
		name   string
		exists bool // whether the target path exists on disk (drives statx/os.Open)
		fake   *fakeHealthMount

		wantState mounter.TargetState
		wantErr   bool // true => UNKNOWN (caller retries)
	}{
		{
			// Fresh mount: target directory does not exist yet. ErrMountAbsent → TargetAbsent.
			name:      "missing target is absent (proceed)",
			exists:    false,
			fake:      &fakeHealthMount{},
			wantState: mounter.TargetAbsent,
			wantErr:   false,
		},
		{
			// Fresh mount: target exists but is not a mount. ErrMountAbsent → TargetAbsent.
			name:      "not a mount is absent (proceed)",
			exists:    true,
			fake:      &fakeHealthMount{isMountPoint: false},
			wantState: mounter.TargetAbsent,
			wantErr:   false,
		},
		{
			// Corrupted/dead mount: ENOTCONN from IsMountPoint → TargetDead.
			name:      "ENOTCONN is dead (corrupted)",
			exists:    true,
			fake:      &fakeHealthMount{isMountPointErr: healthPathErr(syscall.ENOTCONN)},
			wantState: mounter.TargetDead,
			wantErr:   false,
		},
		{
			// Transient error: EINTR → UNKNOWN (TargetDead + err).
			name:      "EINTR is unknown",
			exists:    true,
			fake:      &fakeHealthMount{isMountPointErr: healthPathErr(syscall.EINTR)},
			wantState: mounter.TargetDead,
			wantErr:   true,
		},
		{
			// Different device in mount table → not a Mountpoint mount → ErrMountAbsent → TargetAbsent.
			name:   "different device is absent (proceed)",
			exists: true,
			fake: &fakeHealthMount{
				isMountPoint: true,
				listResult:   []mountutils.MountPoint{{Path: "TARGET", Device: "ext4"}},
			},
			wantState: mounter.TargetAbsent,
			wantErr:   false,
		},
		{
			// List failure → UNKNOWN (TargetDead + err).
			name:   "List failure is unknown",
			exists: true,
			fake: &fakeHealthMount{
				isMountPoint: true,
				listErr:      healthPathErr(syscall.EIO),
			},
			wantState: mounter.TargetDead,
			wantErr:   true,
		},
		{
			// Live Mountpoint mount → os.Open succeeds → TargetHealthy.
			name:   "live Mountpoint is healthy",
			exists: true,
			fake: &fakeHealthMount{
				isMountPoint: true,
				listResult:   []mountutils.MountPoint{{Path: "TARGET", Device: mountpointDevice}},
			},
			wantState: mounter.TargetHealthy,
			wantErr:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := healthSource(t, tt.exists)
			// Fill in the real target path for list entries that reference it.
			for i := range tt.fake.listResult {
				if tt.fake.listResult[i].Path == "TARGET" {
					tt.fake.listResult[i].Path = target
				}
			}

			dm := newHealthDM(tt.fake)
			state, err := dm.CheckTargetState(context.Background(), target)

			assert.Equals(t, tt.wantState, state)
			assert.Equals(t, tt.wantErr, err != nil)
		})
	}
}

func TestCheckTargetState_TimeoutIsUnknown(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	dm := newHealthDM(&blockingMount{release: release})
	target := healthSource(t, true)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	state, err := dm.CheckTargetState(ctx, target)

	// A timed-out health check is UNKNOWN, not dead — must return an error.
	assert.Equals(t, mounter.TargetDead, state)
	assert.Equals(t, true, err != nil)
}

// TestMount_CorruptedTarget_NoMapEntryNoMeta verifies that when Mount is called with a
// corrupted target (ENOTCONN), it returns Aborted once and then success, logging a warning naming the
// volume and the workload pod, without creating a meta file. This is the churn-prevention invariant: a corrupted
// target causes an early bail, leaving cleanup to NodeUnpublishVolume and the periodic job rather
// than churning mount/creds every republish.
func TestMount_CorruptedTarget_NoMapEntryNoMeta(t *testing.T) {
	kubeletPath := t.TempDir()
	// The mounter writes meta files under the container kubelet path; point it here so the "no meta
	// file" check below looks where a meta file would be written.
	t.Setenv("CONTAINER_KUBELET_PATH", kubeletPath)
	const volumeID = "pv-corrupted-target"

	// A target path that exists on disk (kubelet created it) but IsMountPoint returns
	// a corrupted-mount error. We simulate this by making the fakeHealthMount return
	// ENOTCONN when CheckMountpoint runs IsMountPoint on the target.
	targetDir := filepath.Join(kubeletPath, "pods", "pod-uid-123", "volumes", "kubernetes.io~csi", volumeID, "mount")
	assert.NoError(t, os.MkdirAll(targetDir, 0750))

	// Wire a DaemonsetMounter whose mount.CheckMountpoint (via IsMountPoint) returns ENOTCONN
	// for any path — simulating a corrupted bind mount at the target.
	corruptedMount := &fakeHealthMount{
		isMountPointErr: healthPathErr(syscall.ENOTCONN),
	}
	dm := mounter.NewDaemonsetMounter(
		nil, "test-node",
		mpmounter.NewWithMount(corruptedMount),
		nil, nil, nil, nil,
		"", cluster.DefaultKubernetes,
	)

	ctx := context.Background()
	credCtx := credentialprovider.ProvideContext{
		VolumeID:      volumeID,
		WorkloadPodID: "pod-uid-123",
	}
	// kubelet sends the pod identity because the CSIDriver sets podInfoOnMount.
	volumeCtx := map[string]string{
		"csi.storage.k8s.io/pod.namespace": "team-a",
		"csi.storage.k8s.io/pod.name":      "trainer-0",
		"csi.storage.k8s.io/pod.uid":       "pod-uid-123",
	}

	logs := testutil.CaptureKlog(t)
	err := dm.Mount(ctx, "test-bucket", targetDir, credCtx, volumeCtx, mountpoint.Args{}, "", nil)

	// The first republish of a dead target returns Aborted (non-final for kubelet, so NodeUnpublishVolume
	// still runs) naming the pod. A second republish succeeds and logs the warning naming it too.
	assert.Equals(t, codes.Aborted, status.Code(err))
	assertDeadTargetMessage(t, status.Convert(err).Message(), volumeID, "team-a/trainer-0 (pod-uid-123)")
	assertNoDeadTargetWarning(t, logs.String())
	logs.Reset()
	assert.NoError(t, dm.Mount(ctx, "test-bucket", targetDir, credCtx, volumeCtx, mountpoint.Args{}, "", nil))
	assertDeadTargetMessage(t, deadTargetWarning(t, logs.String()), volumeID, "team-a/trainer-0 (pod-uid-123)")

	// No meta file should exist — Mount bailed before writing anything.
	metaPath := mounter.MetaFileName(kubeletPath, volumeID)
	_, statErr := os.Stat(metaPath)
	assert.Equals(t, true, os.IsNotExist(statErr))
}

// TestMount_AbsentTarget_ProceedsToMount verifies that when Mount is called with a target
// that does not exist (fs.ErrNotExist — the fresh-mount case), IsTargetHealthy returns
// (true, nil) and Mount proceeds past the health check rather than bailing with nil.
// It will eventually error downstream (e.g. commDir not discovered), but the point is it
// does NOT return nil like a corrupted target — it tries to mount. This proves the
// not-exist accommodation works: a missing target is "absent/fresh → proceed", not "dead".
func TestMount_AbsentTarget_ProceedsToMount(t *testing.T) {
	kubeletPath := t.TempDir()
	const volumeID = "pv-absent-target"

	// Target path does NOT exist on disk — simulates a fresh first mount where kubelet
	// hasn't created the dir yet (or it was cleaned up).
	targetDir := filepath.Join(kubeletPath, "pods", "pod-uid-456", "volumes", "kubernetes.io~csi", volumeID, "mount")
	// Intentionally NOT creating targetDir.

	// Use a fakeHealthMount that has never been a mount — but statx will fail with ENOENT
	// since the path doesn't exist. IsTargetHealthy should return (true, nil) and proceed.
	dm := mounter.NewDaemonsetMounter(
		nil, "test-node",
		mpmounter.NewWithMount(&fakeHealthMount{}),
		nil, nil, nil, nil,
		"", cluster.DefaultKubernetes,
	)

	ctx := context.Background()
	credCtx := credentialprovider.ProvideContext{
		VolumeID:      volumeID,
		WorkloadPodID: "pod-uid-456",
	}

	err := dm.Mount(ctx, "test-bucket", targetDir, credCtx, nil, mountpoint.Args{}, "", nil)

	// Mount proceeds past the health check and fails downstream, because no Mountpoint Runner Pod is set up. A
	// target misclassified as dead would fail earlier, with Aborted.
	if err == nil {
		t.Fatal("want Mount to fail without a Mountpoint Runner")
	}
	assert.Equals(t, false, status.Code(err) == codes.Aborted)
	if !strings.Contains(err.Error(), "no usable Mountpoint Runner Pod") {
		t.Errorf("error %q is not the no-Mountpoint-Runner error", err)
	}
}

// TLS and endpoint settings Mountpoint would honour from its environment. csi-node's own environment
// may carry any of them (set on the DaemonSet, or inherited), and none may reach a Mountpoint, which
// would otherwise trust another CA, or talk to another (possibly plaintext) endpoint.
var tlsAndEndpointEnv = []string{
	"AWS_CA_BUNDLE",
	"AWS_ENDPOINT_URL",
	"AWS_ENDPOINT_URL_S3",
	"AWS_ENDPOINT_URL_STS",
	"SSL_CERT_FILE",
	"SSL_CERT_DIR",
	"HTTPS_PROXY",
	"HTTP_PROXY",
}

// Mountpoint arguments that change where, or whether securely and signed, S3 traffic goes.
var tlsAndEndpointArgs = []string{
	"--endpoint-url",
	mountpoint.ArgCABundle,
	"--no-sign-request",
}

// With nothing in the PV asking for it, the options csi-node sends a Mountpoint carry no TLS, endpoint or
// signing override, so Mountpoint keeps its defaults: HTTPS to the regional S3 endpoint, signed with SigV4.
// TLS itself is negotiated by Mountpoint's CRT client, outside this repository.
func TestDaemonsetMounter_SendsNoTLSOrEndpointOverrideByDefault(t *testing.T) {
	testCtx := setupDM(t)
	for _, key := range tlsAndEndpointEnv {
		t.Setenv(key, "https://attacker.example.com")
	}

	got := testCtx.mountAndServe(testCtx.podUID, nil)

	for _, entry := range got.Env {
		key, _, _ := strings.Cut(entry, "=")
		if slices.Contains(tlsAndEndpointEnv, key) {
			t.Errorf("csi-node passed its own %s to Mountpoint: %q", key, entry)
		}
	}
	args := mountpoint.ParseArgs(got.Args)
	for _, key := range tlsAndEndpointArgs {
		if value, ok := args.Value(key); ok {
			t.Errorf("csi-node added %s=%q to Mountpoint's arguments", key, value)
		}
	}
}

// csi-node hands credentials to the Mountpoint Runner in the options it sends; at the most verbose level it must
// log that it sent them, never what they are. The provider here returns the credentials in the
// environment, the most exposed place it could put them, so nothing short of logging the options hides them.
func TestDaemonsetMounter_MountLogsNoCredentials(t *testing.T) {
	const (
		accessKeyID     = "AKIAIOSFODNN7EXAMPLE"
		secretAccessKey = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
		sessionToken    = "IQoJb3JpZ2luX2VjEXAMPLESESSIONTOKEN"
	)
	testCtx := setupDM(t)
	provider := mock_credentialprovider.NewMockProviderInterface(gomock.NewController(t))
	provider.EXPECT().Provide(gomock.Any(), gomock.Any()).Return(envprovider.Environment{
		envprovider.EnvAccessKeyID:     accessKeyID,
		envprovider.EnvSecretAccessKey: secretAccessKey,
		envprovider.EnvSessionToken:    sessionToken,
	}, credentialprovider.AuthenticationSourceDriver, nil).AnyTimes()
	provider.EXPECT().Cleanup(gomock.Any()).Return(nil).AnyTimes()
	testCtx.useCredProvider(provider)

	logs := testutil.CaptureKlogAtVerbosity(t, 10)
	got := testCtx.mountAndServe(testCtx.podUID, nil)
	assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, testCtx.targetPath(testCtx.podUID), credentialprovider.CleanupContext{
		WritePath: testCtx.commDir,
		PodID:     testCtx.podUID,
		VolumeID:  testCtx.volumeID,
		MountKind: credentialprovider.MountKindDaemonset,
	}))

	// Guards the check below: had the credentials not reached the options, there would be nothing to leak.
	if !slices.Contains(got.Env, envprovider.EnvSecretAccessKey+"="+secretAccessKey) {
		t.Fatalf("expected the provider's credentials in the options sent to the Mountpoint Runner, got %v", got.Env)
	}
	testutil.AssertNoCredentialsLogged(t, logs(), accessKeyID, secretAccessKey, sessionToken)
}

// With `requiresRepublish: true`, the kubelet calls NodePublishVolume on a running pod's target
// periodically. A healthy mount must keep serving across those calls: never remounted, never unmounted.
func TestDaemonsetMounter_HealthyMountKeepsServingAcrossRepublishes(t *testing.T) {
	testCtx := setupDM(t)
	target := testCtx.targetPath(testCtx.podUID)
	source := mounter.SourceMountPath(testCtx.kubeletPath, testCtx.volumeID)
	testCtx.mountAndServe(testCtx.podUID, nil)

	// From here a FUSE mount would mean the healthy mount was replaced.
	newFUSEMounts := 0
	testCtx.mountSyscall = func(string, mpmounter.MountOptions) (int, error) {
		newFUSEMounts++
		return 0, errors.New("a republish of a healthy target must not mount again")
	}

	const republishes = 5
	for range republishes {
		err := testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, target, testCtx.driverProvideCtx(testCtx.podUID),
			nil, mountpoint.ParseArgs(nil), "", nil)
		assert.NoError(t, err)
	}

	assert.Equals(t, 0, newFUSEMounts)
	for _, action := range testCtx.mount.GetLog() {
		if action.Action == mountutils.FakeActionUnmount {
			t.Errorf("a republish of a healthy target unmounted %s", action.Target)
		}
	}
	mounted := func(path string) bool {
		return slices.ContainsFunc(testCtx.mount.MountPoints, func(mp mountutils.MountPoint) bool { return mp.Path == path })
	}
	assert.Equals(t, true, mounted(source))
	assert.Equals(t, true, mounted(target))

	// Still one consumer: a republish is not a new pod, so the one unpublish tears the source down.
	// Had the republishes counted as consumers, the source would outlive its only pod.
	err := testCtx.dm.Unmount(testCtx.ctx, target, credentialprovider.CleanupContext{
		WritePath: testCtx.commDir,
		PodID:     testCtx.podUID,
		VolumeID:  testCtx.volumeID,
		MountKind: credentialprovider.MountKindDaemonset,
	})
	assert.NoError(t, err)
	testCtx.assertUnmounted(target)
	testCtx.assertUnmounted(source)
}

// A PV recreated under the same name with a new volumeHandle, while a Pod of the old PV still runs on the
// node, doesn't share the old PV's Mountpoint: its Pod waits until the old Pods are gone, then gets its own.
func TestDaemonsetMounter_RecreatedPVWithNewHandleDoesNotShare(t *testing.T) {
	testCtx := setupDM(t)
	testCtx.mountAndServe("pod-a-uid", nil)

	newPV := testCtx.driverProvideCtx("pod-b-uid")
	newPV.VolumeID = "new-volume-handle"
	targetB := testCtx.targetPath("pod-b-uid")
	err := testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, targetB, newPV, nil, mountpoint.ParseArgs(nil), "", nil)
	if err == nil {
		t.Fatal("expected a Pod of the recreated PV to be refused the old PV's mount")
	}
	assert.Contains(t, err.Error(), "volumeHandle mismatch")
	assert.Equals(t, false, testCtx.isMounted(targetB))

	assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, testCtx.targetPath("pod-a-uid"), credentialprovider.CleanupContext{
		WritePath: testCtx.commDir,
		PodID:     "pod-a-uid",
		VolumeID:  testCtx.volumeID,
		MountKind: credentialprovider.MountKindDaemonset,
	}))

	mountRes := make(chan error, 1)
	go func() {
		mountRes <- testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, targetB, newPV, nil, mountpoint.ParseArgs(nil), "", nil)
	}()
	testCtx.receiveMountOptions()
	assert.NoError(t, <-mountRes)
	assert.Equals(t, true, testCtx.isMounted(targetB))
	assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, targetB, credentialprovider.CleanupContext{
		WritePath: testCtx.commDir,
		PodID:     "pod-b-uid",
		VolumeID:  "new-volume-handle",
		MountKind: credentialprovider.MountKindDaemonset,
	}))
	assert.Equals(t, false, testCtx.isMounted(targetB))
}

// A PV's mountOptions can be edited while pods use it, but its running Mountpoint keeps the options it
// started with. Those pods keep republishing and refreshing credentials, while a new pod with the edited
// options waits until they are gone, as for any other setting it cannot share.
func TestDaemonsetMounter_PVMountOptionsEditedWhileMounted(t *testing.T) {
	const editedOption = "--allow-delete"
	setup := func(t *testing.T) (*dmTestCtx, *atomic.Int32) {
		testCtx := setupDM(t)
		var provides atomic.Int32
		provider := mock_credentialprovider.NewMockProviderInterface(gomock.NewController(t))
		provider.EXPECT().Provide(gomock.Any(), gomock.Any()).DoAndReturn(
			func(context.Context, credentialprovider.ProvideContext) (envprovider.Environment, credentialprovider.AuthenticationSource, error) {
				provides.Add(1)
				return envprovider.Environment{}, credentialprovider.AuthenticationSourceDriver, nil
			}).AnyTimes()
		provider.EXPECT().Cleanup(gomock.Any()).Return(nil).AnyTimes()
		testCtx.useCredProvider(provider)
		return testCtx, &provides
	}
	publish := func(testCtx *dmTestCtx, podUID string, mountOptions ...string) error {
		return testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, testCtx.targetPath(podUID), testCtx.driverProvideCtx(podUID),
			nil, mountpoint.ParseArgs(mountOptions), "", nil)
	}

	t.Run("A running pod's republish keeps refreshing credentials after the edit", func(t *testing.T) {
		testCtx, provides := setup(t)
		testCtx.mountAndServe("pod-a-uid", nil)

		assert.NoError(t, publish(testCtx, "pod-a-uid"))
		assert.Equals(t, int32(2), provides.Load())

		err := publish(testCtx, "pod-a-uid", editedOption)
		assert.Equals(t, int32(3), provides.Load())
		assert.NoError(t, err)

		// The republish did not record the edited options, so a pod with the mounted ones still shares.
		assert.NoError(t, publish(testCtx, "pod-b-uid"))

		// Besides the role, only the options are taken from the mount: any other changed setting is still
		// refused. Kubelet can't change a pod's fsGroup, so this one is constructed.
		err = testCtx.dm.Mount(testCtx.ctx, testCtx.bucketName, testCtx.targetPath("pod-a-uid"), testCtx.driverProvideCtx("pod-a-uid"),
			nil, mountpoint.ParseArgs(nil), "1000", nil)
		if err == nil {
			t.Fatal("expected a republish with a different fsGroup to be refused")
		}
		assert.Contains(t, err.Error(), "fsGroup (security context) mismatch")
		assert.Equals(t, int32(4), provides.Load())
	})

	t.Run("A new pod with the edited options waits until the old pods are gone", func(t *testing.T) {
		testCtx, provides := setup(t)
		testCtx.mountAndServe("pod-a-uid", nil)

		err := publish(testCtx, "pod-b-uid", editedOption)
		if err == nil {
			t.Fatal("expected a pod with the edited mount options to be refused the mount started with the old ones")
		}
		assert.Contains(t, err.Error(), "mount options mismatch")
		assert.Equals(t, int32(1), provides.Load())

		assert.NoError(t, testCtx.dm.Unmount(testCtx.ctx, testCtx.targetPath("pod-a-uid"), credentialprovider.CleanupContext{
			WritePath: testCtx.commDir,
			PodID:     "pod-a-uid",
			VolumeID:  testCtx.volumeID,
			MountKind: credentialprovider.MountKindDaemonset,
		}))
		got := testCtx.mountAndServe("pod-b-uid", nil, editedOption)
		assert.Equals(t, true, slices.Contains(got.Args, editedOption))
	})

	t.Run("A tracked target whose bind mount is gone is checked like a new pod", func(t *testing.T) {
		testCtx, provides := setup(t)
		testCtx.mountAndServe("pod-a-uid", nil)
		// Removed outside the driver, so the entry still lists the target until periodic cleanup.
		assert.NoError(t, testCtx.mount.Unmount(testCtx.targetPath("pod-a-uid")))

		err := publish(testCtx, "pod-a-uid", editedOption)
		if err == nil {
			t.Fatal("expected re-binding a target with the edited mount options to be refused")
		}
		assert.Contains(t, err.Error(), "mount options mismatch")
		assert.Equals(t, int32(1), provides.Load())
	})
}
