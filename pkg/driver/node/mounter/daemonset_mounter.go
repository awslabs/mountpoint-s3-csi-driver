// DaemonsetMounter is the s3-csi-node side of the two-daemonset architecture: where s3-csi-node
// (privileged) performs FUSE mounts and passes file descriptors (fds) to the Mountpoint Runner
// DaemonSet (s3-csi-mountpoint-runner, unprivileged) which runs mount-s3 to serve S3 I/O.
//
// The two daemonsets communicate through the Mountpoint Runner Pod's emptyDir volume (commDir).
// s3-csi-node discovers the Mountpoint Runner Pod, its comm dir and whether it has a cache volume,
// re-discovering them when the Mountpoint Runner Pod restarts.
//
// s3-csi-node runs whether or not a Mountpoint Runner Pod runs on its node, since the volumes already
// on the node still need unmounting, and those V1 and V2 mounted, credential refresh. Without one, for
// example when the node can't fit it or pull its image, new mounts fail and the node advertises the
// fallback volume limit (volume_limit.go).
//
// Startup (driver.go):
//
//	DiscoverMountpointRunner -> retries tryDiscoverMountpointRunner for a few seconds; no Mountpoint Runner Pod is not fatal
//	StartCommDirWatch -> background goroutine calling checkCommDir every 5s, or sooner while there is no Mountpoint Runner Pod
//
// Mount:
//
//	CheckTargetState -> load mountpointRunnerPod -> validateCacheRequest -> ProvideCredentials -> Mount (FUSE) -> Send -> waitForMount
//	No Mountpoint Runner Pod? -> signal rediscoverCh, return error
//	Send finds the Mountpoint Runner stale? -> clear it unless the watcher already replaced it, signal rediscoverCh, return error
//
// Background (StartCommDirWatch -> checkCommDir):
//
//	stat(socket) -> healthy? return : tryDiscoverMountpointRunner, every 1s, or every 30s once none was found for 2 minutes
//	every 30s: tryDiscoverMountpointRunner -> more than one Mountpoint Runner Pod? log an error, keep using the first
package mounter

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	mountutils "k8s.io/mount-utils"
	"sigs.k8s.io/controller-runtime/pkg/client"

	crdv2 "github.com/awslabs/mountpoint-s3-csi-driver/pkg/api/v2"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/cluster"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/credentialprovider"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/envprovider"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/targetpath"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/driver/node/volumecontext"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint"
	mpmounter "github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint/mounter"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/mountpoint/mountoptions"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/podmounter/mppod/watcher"
	"github.com/awslabs/mountpoint-s3-csi-driver/pkg/util"
)

const (
	mountpointRunnerPodLabel = "app=s3-csi-mountpoint-runner"
	CommVolumeName           = "comm"
	MountSockName            = "mount.sock"

	// TODO: lower sendOptionsTimeout once the Mountpoint Runner has concurrent accept to reduce blocks on Mount -> Send -> dialWithRetry
	sendOptionsTimeout = 15 * time.Second

	mountReadyTimeout      = 2 * time.Minute
	mountReadyPollInterval = 500 * time.Millisecond

	commDirCheckInterval      = 5 * time.Second
	commDirStaleCheckInterval = 1 * time.Second
	// A Mountpoint Runner missing for longer than commDirFastStaleCheckWindow, which a restart takes, is looked for
	// every commDirSlowStaleCheckInterval instead, so a node that has none, possibly for good, doesn't list
	// pods every second. A mount request still looks right away.
	commDirFastStaleCheckWindow   = 2 * time.Minute
	commDirSlowStaleCheckInterval = 30 * time.Second
	commDirDiscoveryTimeout       = 60 * time.Second
	commDirRediscoveryTimeout     = 15 * time.Second
	// mountpointRunnerPodCheckInterval is how often a running node pod lists Mountpoint Runner Pods to catch more than one on its node.
	mountpointRunnerPodCheckInterval = 30 * time.Second

	// cleanupInterval is how often the periodic cleanup job runs.
	cleanupInterval = 2 * time.Minute

	// cleanupHealthCheckTimeout caps the source health probe so a frozen FUSE daemon can't stall cleanup.
	cleanupHealthCheckTimeout = 10 * time.Second
)

var mountpointRunnerNamespace = os.Getenv("MOUNTPOINT_RUNNER_NAMESPACE")

var mountpointPodNamespace = os.Getenv("MOUNTPOINT_NAMESPACE")

// targetDirPerm is the permission to use while creating target directory if its not exists.
const targetDirPerm = fs.FileMode(0755)

const (
	// csiNodeImageEnv carries this CSI node's own image reference. The chart renders it with the same
	// helper as the s3-plugin and mountpoint-runner container images, so it equals the CSI node's `image:`.
	csiNodeImageEnv = "CSI_NODE_IMAGE"
	// mountpointRunnerContainerName is the container in the s3-csi-mountpoint-runner pod that runs Mountpoint.
	mountpointRunnerContainerName = "mountpoint-runner"
)

// Exported for error matching in tests.
var (
	ErrCommDirDiscoveryFailed       = errors.New("comm dir discovery failed")
	ErrMultipleMountpointRunnerPods = errors.New("multiple running Mountpoint Runner Pods found")
	ErrNoRunningMountpointRunnerPod = errors.New("no running Mountpoint Runner Pod found")
)

// mountpointRunnerPod is what this node's driver needs from the Mountpoint Runner Pod, resolved when it is discovered.
type mountpointRunnerPod struct {
	// name is the Mountpoint Runner Pod's name, for log hints.
	name string
	// daemonSetName is the DaemonSet running the Mountpoint Runner Pod: s3-csi-mountpoint-runner, or s3-csi-mountpoint-runner-<name> for an additionalDaemonSets entry.
	daemonSetName string
	// comm directory for communicating with Mountpoint Runner Pod.
	commDir string
	// cacheVolume is the volume named `cache` the Mountpoint Runner Pod mounts for its Mountpoints, or nil if it has none.
	cacheVolume *corev1.Volume
	// image is the mountpoint-runner container's `image:` ("" if the container is missing). It is fixed for the
	// pod's lifetime; a new Mountpoint Runner Pod gets a new comm dir, which triggers re-discovery.
	image string
	// maxVolumes is the Mountpoint Runner Pod's MountpointRunnerMaxVolumesLabel, or -1 if it has none.
	maxVolumes int64
}

// MountpointRunnerMaxVolumesLabel is the Mountpoint Runner Pod label the chart sets to its entry's maxVolumesPerNode.
const MountpointRunnerMaxVolumesLabel = "s3.csi.aws.com/max-volumes-per-node"

// mountSyscallFunc performs the FUSE mount and returns the fd. Injectable for testing.
type mountSyscallFunc func(target string, opts mpmounter.MountOptions) (int, error)

// bindMountSyscallFunc performs a bind mount. Injectable for testing.
type bindMountSyscallFunc func(source, target string) error

// mountInfoProviderFunc reads the kernel mount table. Injectable for testing.
type mountInfoProviderFunc func() ([]mountutils.MountInfo, error)

// beforeVolumeLockFunc runs each time Mount is about to take its volume's lock. Injectable for testing.
type beforeVolumeLockFunc func()

// DaemonsetMounter is a [Mounter] that delegates Mountpoint process management
// to the Mountpoint Runner DaemonSet running on the same node. It communicates via the
// Mountpoint Runner Pod's emptyDir volume, accessed through the kubelet pod directory.
type DaemonsetMounter struct {
	clientset    kubernetes.Interface
	nodeID       string
	kubeletPath  string
	mount        *mpmounter.Mounter
	credProvider credentialprovider.ProviderInterface

	kubernetesVersion string
	variant           cluster.Variant

	// mountpointRunner caches what was discovered about the Mountpoint Runner Pod (nil = stale or none). Store a found one with setMountpointRunner.
	// rediscoverCh wakes the background watcher to re-discover immediately.
	mountpointRunner atomic.Pointer[mountpointRunnerPod]
	rediscoverCh     chan struct{}
	// lastCommDir is the last discovered Mountpoint Runner Pod's comm dir, kept while it is stale so rediscovery
	// can find the same pod. Only discovery uses it, which runs at startup and then on the watch goroutine.
	lastCommDir string

	// limit and the fields below decide the volume limit this node advertises; see VolumeLimit.
	limit                     volumeLimitState
	fallbackVolumeLimit       int64
	staleVolumeLimitWarnAfter time.Duration

	// Injectable for testing. nil = use default.
	mountSyscall      mountSyscallFunc
	bindMountSyscall  bindMountSyscallFunc
	mountInfoProvider mountInfoProviderFunc
	chown             chownFunc
	chmod             chmodFunc
	beforeVolumeLock  beforeVolumeLockFunc

	// mountMap tracks shared source mounts for process sharing.
	// Mount/Unmount use reference-counted sharing via this map.
	mountMap *MountMap

	// uidAllocator hands out the per-mount UID/GID each Mountpoint process runs as.
	// Repopulated from the persisted metadata by RebuildMountMap before any mount is served.
	uidAllocator *UIDAllocator

	// deadTargets records the dead targets already reported to kubelet with an error (see
	// deadTargetMessage), so each produces one FailedMount event.
	deadTargets deadTargets

	// s3paCache is the controller-runtime informer cache for MountpointS3PodAttachment CRs.
	// Used during the V2->V3 upgrade to resolve the committed IAM role ARN for a legacy
	// V2 Mountpoint Pod. May be nil when legacy V2 support is disabled.
	s3paCache client.Reader
	// legacyPodWatcher caches this node's V2 Mountpoint Pods. Set together with s3paCache.
	legacyPodWatcher *watcher.Watcher

	// ownImage is this CSI node's image reference, from CSI_NODE_IMAGE. Empty disables the image check.
	ownImage string
}

// NewDaemonsetMounter creates a new [DaemonsetMounter].
// mountSyscall, bindMountSyscall, and mountInfoProvider may be nil,
// in which case the default implementations are used.
func NewDaemonsetMounter(clientset kubernetes.Interface, nodeID string, mount *mpmounter.Mounter,
	credProvider credentialprovider.ProviderInterface, mountSyscall mountSyscallFunc, bindMountSyscall bindMountSyscallFunc, mountInfoProvider mountInfoProviderFunc, kubernetesVersion string, variant cluster.Variant) *DaemonsetMounter {
	ownImage := os.Getenv(csiNodeImageEnv)
	if ownImage == "" {
		klog.Warningf("DaemonsetMounter: %s is not set; the s3-csi-node / Mountpoint Runner image check is disabled", csiNodeImageEnv)
	}
	return &DaemonsetMounter{
		ownImage:          ownImage,
		clientset:         clientset,
		nodeID:            nodeID,
		kubeletPath:       util.ContainerKubeletPath(),
		mount:             mount,
		credProvider:      credProvider,
		kubernetesVersion: kubernetesVersion,
		variant:           variant,
		rediscoverCh:      make(chan struct{}, 1),

		staleVolumeLimitWarnAfter: defaultStaleVolumeLimitWarnAfter,

		mountSyscall:      mountSyscall,
		bindMountSyscall:  bindMountSyscall,
		mountInfoProvider: mountInfoProvider,
		mountMap:          NewMountMap(),
		uidAllocator:      NewUIDAllocator(),
	}
}

// DeadTargetsForTesting returns how many dead targets are recorded as already reported.
func (dm *DaemonsetMounter) DeadTargetsForTesting() int {
	return dm.deadTargets.len()
}

// UIDInUseForTesting reports whether the allocator still holds `uid`. Tests outside this package
// need it to tell a released UID from one that is merely no longer in use by any mount.
func (dm *DaemonsetMounter) UIDInUseForTesting(uid uint32) bool {
	return dm.uidAllocator.InUse(uid)
}

// ReplaceBeforeVolumeLockForTesting sets fn to run each time Mount is about to take its volume's lock.
func (dm *DaemonsetMounter) ReplaceBeforeVolumeLockForTesting(fn beforeVolumeLockFunc) {
	dm.beforeVolumeLock = fn
}

// SetLegacyV2Caches sets the MountpointS3PodAttachment cache and the Mountpoint Pod watcher used for
// V2 legacy mount credential refresh. Called at startup only when SUPPORT_LEGACY_POD_MOUNTS is enabled.
func (dm *DaemonsetMounter) SetLegacyV2Caches(s3paCache client.Reader, podWatcher *watcher.Watcher) {
	dm.s3paCache = s3paCache
	dm.legacyPodWatcher = podWatcher
}

// Mount mounts the given S3 bucket at the target path with process sharing support.
//
// Two mounts are involved: the source is the volume's single FUSE mount (one Mountpoint process,
// shared by every pod on this node using the PV), and the target is this pod's bind mount of the
// source. A Mountpoint exit kills both.
//
// Flow:
//  1. If the target is still mounted but dead, return Aborted the first time this target is seen dead,
//     and log a warning and return success after that, before touching any mount or credential state
//     (see deadTargetMessage). The pod's containers already hold that bind mount, so remounting
//     the source would not reach them; the workload pod must be recreated. The dead target is
//     deliberately left mounted, so a container that restarts in the meantime fails closed ("Transport
//     endpoint is not connected") instead of seeing an empty node directory.
//     Do not unmount and remount the target here: between the unmount and the new bind mount the
//     target is a plain directory on the node's disk, so a container restarting in that window reads
//     an empty volume and its writes go to the node's root disk, hidden once the new mount lands.
//     Recovery needs a gap-free target replacement, which isn't available.
//  2. Acquire per-volume lock via MountMap (serializes concurrent NodePublishVolume for same PV)
//     - Source mounted but target not mounted at step 1 → check target again: healthy → step 6, dead → step 1
//  3. If source is mounted, check source health:
//     - Dead source → mark sourceMounted=false (fall through to step 4). Safe to remount: a pod
//     already bound to this source would have a dead target too and stopped at step 1.
//     - Healthy source → validate compatibility (reject incompatible params before any cred writes)
//  4. If source not mounted (fresh, dead-source recovery, or prior failed attempt):
//     - Clean up any stale resources via cleanupMount (idempotent); fail mount if cleanup fails
//     - Claim a UID from the allocator unless the entry already holds one
//     - Write meta file (the durable record of that UID), set SourcePath/CommDir on the entry
//  5. Provision credentials, written owned by the entry's UID (under lock to avoid race with
//     cleanup on failure)
//  6. If target is already mounted (republish/retry): creds refreshed above, return early
//  7. If source is mounted (healthy) → bind mount to target, bump refcount unless Targets already holds it
//  8. If source not mounted → FUSE mount at source, send the UID to the Mountpoint Runner so it runs
//     Mountpoint under it, bind mount source → target, set sourceMounted=true and refcount=1
//
// Error handling:
//   - If fuseMount or bindMount fails, cleanupMount is called. If cleanup succeeds, the meta file is
//     removed, the UID released and the map entry deleted (clean slate for next retry). If cleanup
//     fails, all three are preserved so the next retry enters step 4 and retries cleanup before
//     proceeding.
//   - If credential provisioning fails and the source is not yet mounted, the meta file is removed,
//     the UID released and the map entry deleted. If the source is already mounted all three are
//     preserved.
//   - If the Mountpoint Runner is stale when sending the mount request, it is cleared (unless the watcher
//     already replaced it) and the watcher is signaled to rediscover.
func (dm *DaemonsetMounter) Mount(ctx context.Context, bucketName string, target string,
	credentialCtx credentialprovider.ProvideContext, volumeCtx map[string]string, args mountpoint.Args, fsGroup string, userEnv envprovider.Environment) error {

	// Extract PV name from target path
	// Target path format: /var/lib/kubelet/pods/<podUID>/volumes/kubernetes.io~csi/<pv-name>/mount.
	parsedTarget, err := targetpath.Parse(target)
	if err != nil {
		return fmt.Errorf("failed to parse target path %q: %w", target, err)
	}
	volumeID := parsedTarget.VolumeID // This is the PV name

	// Check target health
	//   - (TargetAbsent, nil):  target is absent/fresh — proceed with mount.
	//   - (TargetHealthy, nil): target is healthy and mounted (republish/legacy).
	//   - (TargetDead, nil):    target mount is dead/corrupted — Aborted the first time, then a Warning and nil (step 1).
	//   - (_, err):             UNKNOWN — let kubelet retry.
	targetState, targetErr := dm.CheckTargetState(ctx, target)
	if targetErr != nil {
		return fmt.Errorf("cannot determine health of target %q for volume %s, will retry: %w", target, credentialCtx.VolumeID, targetErr)
	}
	if targetState == TargetDead {
		return dm.reportDeadTarget(target, volumeID, credentialCtx.WorkloadPodID, volumeCtx)
	}
	dm.deadTargets.forget(target)

	// Handle legacy mounts — only for healthy mounted targets that are NOT already tracked
	// as V3 mounts. A target tracked in the V3 MountMap is a V3 republish and must skip the
	// V1/V2 legacy detection entirely.
	if targetState == TargetHealthy && !dm.isV3TrackedTarget(volumeID, target) {
		// V1 (systemd) check: target is mounted with zero bind-mount references.
		if dm.isSystemDMountpoint(target) {
			klog.Infof("DaemonsetMounter: target %s is a legacy V1 (systemd) mount for volume %s, will only refresh credentials", target, credentialCtx.VolumeID)
			credentialCtx.SetAsSystemDMountpoint()
			credentialsPath := hostPluginDirWithDefault()
			credentialCtx.SetWriteAndEnvPath(credentialsPath, credentialsPath)

			if _, _, err := dm.credProvider.Provide(ctx, credentialCtx); err != nil {
				klog.Errorf("DaemonsetMounter: failed to refresh V1 (systemd) credentials for %q: %v", target, err)
				return fmt.Errorf("failed to provide systemd credentials: %w", err)
			}
			return nil
		}

		// V2 (pod-mounter) check: the target's FUSE source lives under the V2 source dir ("mnt"),
		// whereas V3 sources live under "v3_mnt". If the target bind-mounts from a source under the
		// V2 dir, it's a legacy V2 mount and we refresh its credentials via the V2 path.
		isV2, err := dm.isLegacyV2Mount(target)
		if err != nil {
			return fmt.Errorf("failed to determine if target %q is a legacy V2 mount for volume %s, will retry: %w", target, credentialCtx.VolumeID, err)
		}
		if isV2 {
			klog.Infof("DaemonsetMounter: target %s is a legacy V2 (pod-mounter) mount for volume %s, will refresh credentials", target, credentialCtx.VolumeID)
			return dm.handleLegacyV2Refresh(ctx, volumeID, credentialCtx, fsGroup)
		}
	}

	// Load the discovered Mountpoint Runner Pod once per NodePublishVolume to ensure credentials, cache and
	// mount options are sent to the same Mountpoint Runner instance. Prevents the race where Mountpoint Runner Pod
	// restarts between provideCredentials and fuseMount, causing mount-s3 to start without creds.
	mountpointRunner := dm.mountpointRunner.Load()
	if mountpointRunner == nil {
		// Look again now rather than on the backed-off schedule, since a workload is waiting for it.
		dm.requestRediscovery()
		return fmt.Errorf("no usable Mountpoint Runner Pod on node %s yet, so it can't mount new S3 volumes. "+
			"Kubelet retries the mount until it can. %s", dm.nodeID, dm.helpMessageForCheckingMountpointRunnerPodStatus())
	}

	newTarget := targetState == TargetAbsent

	// Decide whether this mount caches, rejecting a cache request this node cannot serve.
	caches, err := validateCacheRequest(args, volumeCtx, volumeID, mountpointRunner, newTarget)
	if err != nil {
		return err
	}
	// Discard any PV supplied path (repeated cache mount options scenario - must remove all args)
	for args.Has(mountpoint.ArgCache) {
		args.Remove(mountpoint.ArgCache)
	}
	// The Mountpoint Runner picks the PV's directory
	if caches {
		args.Set(mountpoint.ArgCache, mountpoint.ArgNoValue)
	}
	// The kubelet republishes a mounted target periodically, so a PV's deprecated settings are warned about on a new target only.
	if newTarget {
		warnDeprecatedCacheSettings(volumeCtx, volumeID, mountpointRunner)
	}

	// All paths (republish, share, new mount) go through mountOrShareSource
	// which holds the per-volume lock and validates compatibility before any
	// credential writes.
	return dm.mountOrShareSource(ctx, bucketName, target, volumeID, mountpointRunner, credentialCtx, volumeCtx, args, fsGroup, userEnv, targetState == TargetHealthy)
}

// deadTargetMessage describes a target whose bind mount still exists but whose Mountpoint has exited,
// for example because the Mountpoint Runner Pod serving it on this node restarted (the Mountpoint Runner Pod, or a legacy
// V2 Mountpoint Pod). "Dead" is any errno mount-utils IsCorruptedMnt treats as a corrupted mount
// (ENOTCONN, ESTALE, EIO, EACCES, EHOSTDOWN, EWOULDBLOCK); IsHealthyMountpoint logs which one at V(2).
// A running container keeps the dead mount: a new mount at the target is not visible to it, so the
// workload pod has to be recreated.
//
// The first time Mount sees a target dead it returns this as an Aborted error, so kubelet records one
// FailedMount Warning Event on the pod (the gRPC interceptor logs it). Aborted is non-final for kubelet,
// so the volume stays tracked and NodeUnpublishVolume still runs. Every later republish logs it as a
// Warning and returns success: kubelet keeps one retry backoff per volume on the node, shared by every
// pod using it (the CSI plugin is device-mountable, so the operation key has no pod name), so an error
// on every republish would double that backoff up to ~2 minutes and delay healthy pods publishing the
// same volume, including a pod recreated to replace this one. Each dead pod still adds one failure;
// when several dead pods of one volume first retry back to back, their failures compound that backoff
// until the next success (see deadTargets). Apart from recording the target as reported, Mount bails
// before touching any mount or credential state, so a republish of a dead target never churns
// credentials or the shared source.
func deadTargetMessage(pvName, podUID string, volumeCtx map[string]string) string {
	namespace, name := volumeCtx[volumecontext.CSIPodNamespace], volumeCtx[volumecontext.CSIPodName]
	var pod string
	switch {
	case namespace != "" && name != "":
		pod = fmt.Sprintf("%s/%s (%s)", namespace, name, podUID)
	case name != "":
		pod = fmt.Sprintf("%s (%s)", name, podUID)
	case namespace != "":
		pod = fmt.Sprintf("with UID %s in namespace %s", podUID, namespace)
	default:
		pod = "with UID " + podUID
	}
	return fmt.Sprintf("Mountpoint has stopped; delete and recreate this pod to remount the volume. "+
		"Volume %s, pod %s", pvName, pod)
}

// mountOrShareSource implements the process sharing Mount flow using MountMap.
func (dm *DaemonsetMounter) mountOrShareSource(ctx context.Context, bucketName string, target string,
	volumeID string, mountpointRunner *mountpointRunnerPod, credentialCtx credentialprovider.ProvideContext,
	volumeCtx map[string]string, args mountpoint.Args, fsGroup string, userEnv envprovider.Environment, targetIsMounted bool) error {

	entry := dm.lockCanonicalEntry(volumeID)
	defer entry.mu.Unlock()

	// Look again under the lock: a kubelet retry may find the publish it waited for has bound this target, or that
	// it has died since. Not gated on entry.Targets, which a remount resets; for a new pod it is a cheap stat.
	if !targetIsMounted && entry.sourceMounted {
		state, err := dm.CheckTargetState(ctx, target)
		if err != nil {
			return fmt.Errorf("cannot determine health of target %q for volume %s, will retry: %w", target, credentialCtx.VolumeID, err)
		}
		switch state {
		case TargetAbsent:
			// Still not mounted: bind it below.
		case TargetHealthy:
			// Already bound: refresh credentials below, bind nothing.
			targetIsMounted = true
		case TargetDead:
			return dm.reportDeadTarget(target, volumeID, credentialCtx.WorkloadPodID, volumeCtx)
		}
	}

	// Build mount params for this request — used for validation and stored on first mount.
	incomingParams := MountParams{
		MountOptions:         args.SortedList(),
		AuthenticationSource: credentialCtx.AuthenticationSource,
		ServiceAccountName:   credentialCtx.ServiceAccountName,
		PodNamespace:         credentialCtx.PodNamespace,
		FSGroup:              fsGroup,
		VolumeHandle:         credentialCtx.VolumeID,
	}

	// The role is the one field read from the cluster rather than the request: the service account's
	// current one, or for a republish the one the volume was mounted with.
	if credentialCtx.AuthenticationSource == credentialprovider.AuthenticationSourcePod {
		roleARN, err := dm.podRoleARN(ctx, entry, credentialCtx, targetIsMounted)
		if err != nil {
			// Drop the blank entry GetOrCreate inserted for a first mount, as prepareFreshMount does;
			// periodic cleanup skips entries with an empty SourcePath.
			if !entry.sourceMounted && entry.SourcePath == "" {
				dm.mountMap.Delete(volumeID)
			}
			return err
		}
		incomingParams.ServiceAccountEKSRoleARN = roleARN
	}

	// A republish keeps the options its Mountpoint started with, as it keeps the role: a PV's edited
	// mountOptions reach only a new Mountpoint, so they must not fail the running pod's credential refresh.
	if targetIsMounted && entry.sourceMounted {
		incomingParams.MountOptions = entry.Params.MountOptions
	}

	if err := dm.resolveExistingSource(ctx, entry, volumeID, &incomingParams); err != nil {
		return err
	}

	if !entry.sourceMounted {
		if err := dm.prepareFreshMount(entry, volumeID, mountpointRunner.commDir, incomingParams, credentialCtx); err != nil {
			return err
		}
	}

	// The Mountpoint process got its credential environment when it started, so keep providing the
	// role it started with (entry.Params, which matches incomingParams unless this is a republish).
	if credentialCtx.AuthenticationSource == credentialprovider.AuthenticationSourcePod {
		credentialCtx.SetServiceAccountEKSRoleARN(entry.Params.ServiceAccountEKSRoleARN)
	}

	// Lock down the paths every mount shares before writing this mount's credentials, so no
	// Mountpoint can create entries in the comm directory or reach the mount request socket.
	if err := dm.secureSharedPaths(entry.CommDir); err != nil {
		return fmt.Errorf("failed to secure shared paths for volume %s: %w", volumeID, err)
	}

	// Provision credentials under the lock. We always use entry.CommDir which is set above
	// (either from an existing healthy entry, or freshly assigned from the Mountpoint Runner's comm dir on new mount).
	// This ensures credentials are written to the same location that cleanup will look at.
	credsEnv, authSource, err := dm.provideCredentials(ctx, entry.CommDir, volumeID, entry.Uid, &credentialCtx)
	if err != nil {
		// Only tear down if the source mount is not present or stale.
		if !entry.sourceMounted {
			if tearErr := dm.teardownEntry(volumeID, entry, credentialCtx.ToCleanupCtx()); tearErr != nil {
				klog.Errorf("DaemonsetMounter: cleanup after credential provisioning failed for volume %s: %v (will retry)", volumeID, tearErr)
			}
		}
		return fmt.Errorf("failed to provide credentials for volume %s: %w. %s", volumeID, err, dm.helpMessageForGettingNodeLogs())
	}

	// Idempotency: if target is already mounted (republish/retry), creds are refreshed above, done.
	if targetIsMounted {
		klog.V(4).Infof("DaemonsetMounter: target %s is already mounted, credentials refreshed", target)
		return nil
	}

	if entry.sourceMounted {
		// Source was confirmed healthy above. Bind mount to new target.
		if err := dm.BindMount(entry.SourcePath, target); err != nil {
			return err
		}
		// Already in Targets if its bind mount went without the driver unmounting it: counted once.
		if !slices.Contains(entry.Targets, target) {
			entry.RefCount++
			entry.Targets = append(entry.Targets, target)
		}
		klog.V(4).Infof("DaemonsetMounter: shared existing mount for volume %s → %s (refcount=%d)",
			volumeID, target, entry.RefCount)
		return nil
	}

	// New mount: FUSE mount at source, then bind to target.

	if err := dm.fuseMount(ctx, bucketName, entry.SourcePath, volumeID, mountpointRunner, entry.Uid, args, userEnv, credsEnv, authSource); err != nil {
		if tearErr := dm.teardownEntry(volumeID, entry, credentialCtx.ToCleanupCtx()); tearErr != nil {
			klog.Errorf("DaemonsetMounter: cleanup after fuseMount failed for volume %s: %v (will retry)", volumeID, tearErr)
		}
		return err
	}

	// Bind mount source → target.
	if err := dm.BindMount(entry.SourcePath, target); err != nil {
		if tearErr := dm.teardownEntry(volumeID, entry, credentialCtx.ToCleanupCtx()); tearErr != nil {
			klog.Errorf("DaemonsetMounter: cleanup after BindMount failed for volume %s: %v (will retry)", volumeID, tearErr)
		}
		return err
	}

	// Populate entry — SourcePath and CommDir already set above.
	entry.RefCount = 1
	entry.Targets = []string{target}
	entry.sourceMounted = true

	klog.V(4).Infof("DaemonsetMounter: new shared mount for volume %s at source %s → %s", volumeID, entry.SourcePath, target)
	return nil
}

// lockCanonicalEntry returns this volume's entry, locked. The retry handles a concurrent unmount
// deleting the entry between the lookup and the lock: the one we hold would then be orphaned, and
// anything written through it lost.
func (dm *DaemonsetMounter) lockCanonicalEntry(volumeID string) *MountEntry {
	if dm.beforeVolumeLock != nil {
		dm.beforeVolumeLock()
	}
	for {
		entry, _ := dm.mountMap.GetOrCreate(volumeID)
		entry.mu.Lock()
		if dm.mountMap.Get(volumeID) == entry {
			return entry
		}
		entry.mu.Unlock()
	}
}

// reportDeadTarget returns Aborted the first time target is seen dead, and nil after (see deadTargetMessage).
func (dm *DaemonsetMounter) reportDeadTarget(target, volumeID, podUID string, volumeCtx map[string]string) error {
	msg := deadTargetMessage(volumeID, podUID, volumeCtx)
	if dm.deadTargets.firstReport(target) {
		// The gRPC interceptor logs the returned error, so there is no separate log line here.
		return status.Error(codes.Aborted, msg)
	}
	klog.Warningf("DaemonsetMounter: %s (target %s)", msg, target)
	return nil
}

// podRoleARN returns the IAM role ARN a pod-level mount request is for, "" meaning EKS Pod Identity.
// Caller must hold entry.mu.
//
// A volume's Mountpoint keeps the credential environment it started with: for IRSA the role ARN, for EKS
// Pod Identity the agent's URI. So a republish of an already mounted target keeps the role the source was
// mounted with, without reading the service account. Any other request uses the service account's current
// role, so a pod whose role differs from the mounted one is rejected by ValidateCompatibility rather than
// served by the old role.
func (dm *DaemonsetMounter) podRoleARN(ctx context.Context, entry *MountEntry,
	credentialCtx credentialprovider.ProvideContext, targetIsMounted bool) (string, error) {
	if targetIsMounted && entry.sourceMounted {
		return entry.Params.ServiceAccountEKSRoleARN, nil
	}
	return credentialprovider.ServiceAccountRoleARN(ctx, dm.clientset.CoreV1(), credentialCtx.PodNamespace, credentialCtx.ServiceAccountName)
}

// resolveExistingSource decides what to do with an entry that believes its source is mounted: share
// it, or clear sourceMounted so the caller re-establishes it. Caller must hold entry.mu.
func (dm *DaemonsetMounter) resolveExistingSource(ctx context.Context, entry *MountEntry, volumeID string, incoming *MountParams) error {
	if !entry.sourceMounted {
		return nil
	}

	healthy, err := dm.IsSourceHealthy(ctx, entry.SourcePath)
	switch {
	case err != nil:
		// Health could not be determined (transient error or timeout). Fail closed: do NOT tear down a
		// possibly-live source out from under active consumers. kubelet retries NodePublishVolume.
		return fmt.Errorf("cannot determine health of existing source mount for volume %s, will retry: %w", volumeID, err)
	case !healthy:
		klog.V(2).Infof("DaemonsetMounter: source %s is dead for volume %s, will clean up and re-mount", entry.SourcePath, volumeID)
		entry.sourceMounted = false
		return nil
	default:
		// Healthy source — enforce compatibility before any credential writes.
		if err := entry.Params.ValidateCompatibility(incoming); err != nil {
			return fmt.Errorf("cannot share mount for volume %s: %w", volumeID, err)
		}
		return nil
	}
}

// prepareFreshMount gives the entry everything a mount needs before one is made: a clean slate, the
// volume's handle, its paths, a UID, and a meta file recording them. Caller must hold entry.mu.
func (dm *DaemonsetMounter) prepareFreshMount(entry *MountEntry, volumeID, commDir string,
	incomingParams MountParams, credentialCtx credentialprovider.ProvideContext) error {

	// Set before the cleanup below so that it covers the credential directory. This prevents one left
	// by an earlier mount from being adopted instead of discarded.
	entry.CommDir = commDir

	// Ensure no associated resources (credentials, error file, FUSE mount, source directory) are left
	// behind from a previous attempt or dead source. cleanupMount is idempotent.
	if err := dm.cleanupMount(entry, credentialCtx.ToCleanupCtx()); err != nil {
		return fmt.Errorf("failed to clean up stale resources for volume %s, cannot proceed with fresh mount: %w", volumeID, err)
	}

	// First mount for this PV on the node — enforce per-node volumeHandle uniqueness here so the check
	// runs once per entry, not on every republish/share. credentialCtx.VolumeID is the CSI volumeHandle;
	// volumeID is the PV name. Released in MountMap.Delete on teardown.
	if err := dm.mountMap.ClaimHandle(credentialCtx.VolumeID, volumeID); err != nil {
		// Drop the blank entry GetOrCreate inserted for this PV; otherwise it lingers, since periodic
		// cleanup skips entries with an empty SourcePath.
		dm.mountMap.Delete(volumeID)
		return fmt.Errorf("cannot mount volume %s: %w", volumeID, err)
	}

	entry.Params = incomingParams
	entry.SourcePath = SourceMountPath(dm.kubeletPath, volumeID)

	// Claim the UID this mount's Mountpoint will run as, unless this entry already holds one. The
	// allocator never returns zero, so a zero means none was assigned. Nothing runs as the UID yet,
	// since cleanupMount above has unmounted the source.
	if entry.Uid == 0 {
		uid, err := dm.uidAllocator.Allocate()
		if err != nil {
			// Nothing has been created for this mount yet, so drop the entry rather than leave it holding
			// its volumeHandle claim until the periodic cleanup.
			dm.mountMap.Delete(volumeID)
			return fmt.Errorf("failed to allocate a UID for volume %s: %w", volumeID, err)
		}
		entry.Uid = uid
	}

	if err := WriteMeta(dm.kubeletPath, entry); err != nil {
		return fmt.Errorf("failed to write meta for volume %s, cannot proceed with mount: %w", volumeID, err)
	}
	return nil
}

// fuseMount performs the FUSE mount + FD send + wait cycle at the given path.
// Credentials are already provisioned by the caller (Mount).
// mountpointRunner is the caller's single mountpointRunnerPod load per NodePublishVolume.
func (dm *DaemonsetMounter) fuseMount(ctx context.Context, bucketName string, mountPath string,
	volumeID string, mountpointRunner *mountpointRunnerPod, uid uint32, args mountpoint.Args, userEnv envprovider.Environment, credsEnv envprovider.Environment, authSource credentialprovider.AuthenticationSource) error {

	if err := os.MkdirAll(mountPath, targetDirPerm); err != nil {
		return fmt.Errorf("failed to create mount directory %q: %w", mountPath, err)
	}

	mountOpts := mpmounter.MountOptions{
		ReadOnly:   args.Has(mountpoint.ArgReadOnly),
		AllowOther: args.Has(mountpoint.ArgAllowOther) || args.Has(mountpoint.ArgAllowRoot),
	}
	fd, err := dm.mountSyscallWithDefault(mountPath, mountOpts)
	if err != nil {
		return fmt.Errorf("failed to mount FUSE at %q: %w", mountPath, err)
	}

	fdClosed := false
	defer func() {
		if !fdClosed {
			dm.closeFUSEDevFD(fd)
		}
	}()

	args.Remove(mountpoint.ArgReadOnly)

	// Set after the process sharing key is taken from args above, so it stays out of that key and the saved meta.
	args.Set(mountpoint.ArgUserAgentPrefix, UserAgent(authSource, dm.kubernetesVersion, dm.variant))

	// If not specified, pass default --uid and --gid so the files Mountpoint serves do not appear owned
	// by its process UID.
	mpUID := strconv.FormatInt(*cluster.DefaultMountpointUID, 10)
	args.SetIfAbsent(mountpoint.ArgUid, mpUID)
	args.SetIfAbsent(mountpoint.ArgGid, mpUID)

	env := envprovider.Environment{}
	env.Merge(userEnv)
	env.Merge(envprovider.Default())
	env.Merge(credsEnv)

	if maxAttempts, ok := args.Remove(mountpoint.ArgAWSMaxAttempts); ok {
		env.Set(envprovider.EnvMaxAttempts, maxAttempts)
	}

	sockPath := filepath.Join(mountpointRunner.commDir, MountSockName)
	errFilePath := filepath.Join(mountpointRunner.commDir, GetErrorFileName(volumeID))
	// cleanupMount consumed any earlier file just before this, so one found here was written since, e.g. by a
	// Mountpoint of a timed-out attempt exiting late. Removed so it is not taken as this mount's result.
	if reason, found, err := consumeErrorFile(errFilePath); found {
		klog.Warningf("DaemonsetMounter: removed a late error file of volume %s (%q), err=%v", volumeID, reason, err)
	}

	klog.V(4).Infof("DaemonsetMounter: sending mount options (mount %s) to %s", volumeID, sockPath)

	sendCtx, sendCancel := context.WithTimeout(ctx, sendOptionsTimeout)
	defer sendCancel()

	err = mountoptions.Send(sendCtx, sockPath, mountoptions.Options{
		Fd:         fd,
		BucketName: bucketName,
		Args:       args.SortedList(),
		Env:        env.List(),
		VolumeId:   volumeID,
		Uid:        uid,
		Gid:        uid,
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || os.IsPermission(err) || errors.Is(err, context.DeadlineExceeded) {
			klog.V(4).Infof("DaemonsetMounter: comm dir may be stale, signaling re-discovery")
			// Clear only the Mountpoint Runner this mount used, not one the watcher has rediscovered since.
			dm.mountpointRunner.CompareAndSwap(mountpointRunner, nil)
			dm.requestRediscovery()
		}
		// The Mountpoint Runner this mount used, which may have just been cleared from dm.mountpointRunner above.
		return fmt.Errorf("failed to send mount options (mount %s): %w. %s", volumeID, err, dm.helpMessageForGettingLogsOf(mountpointRunner, volumeID))
	}

	dm.closeFUSEDevFD(fd)
	fdClosed = true

	err = dm.waitForMount(ctx, mountPath, volumeID, errFilePath)
	if err != nil {
		return err
	}

	return nil
}

// Unmount unmounts the target path with process sharing awareness.
//
// Flow:
//  1. Unmounts the bind mount at target
//  2. Decrements refcount in MountMap
//  3. If refcount reaches 0, unmounts the FUSE source and removes the entry
//
// A healthy legacy V1 (systemd) target that isn't tracked as a V3 target is unmounted directly. With
// legacy systemd support on, any V1 credential files of this pod and volume are removed once the
// target is unmounted, whichever path it took.
//
// A reported dead target (see deadTargets) is forgotten only once its unmount succeeds: a failed
// unmount leaves the dead mount, already reported.
func (dm *DaemonsetMounter) Unmount(ctx context.Context, target string, credentialCtx credentialprovider.CleanupContext) error {
	// Extract PV name from target path, used by both the V1 check and the V3 unmount flow.
	parsedTarget, err := targetpath.Parse(target)
	if err != nil {
		return fmt.Errorf("failed to parse target path %q: %w", target, err)
	}
	volumeID := parsedTarget.VolumeID // This is the PV name

	// Handle V1 (systemd) legacy mounts
	// Check IsMountPoint first — if not mounted, isSystemDMountpoint would falsely match
	// (zero refs on an unmounted path). Skip targets tracked as V3, as Mount does: a V3 target
	// whose source mount is gone also has zero refs, and must go through releaseTarget.
	isMounted, mountErr := dm.IsMountPoint(target)
	if mountErr == nil && isMounted && !dm.isV3TrackedTarget(volumeID, target) && dm.isSystemDMountpoint(target) {
		klog.Infof("DaemonsetMounter: unmounting legacy V1 (systemd) mount at %s for volume %s", target, credentialCtx.VolumeID)
		if err := dm.unmountIfMounted(target); err != nil {
			return fmt.Errorf("failed to unmount V1 (systemd) target %q: %w", target, err)
		}
		dm.deadTargets.forget(target)
		dm.cleanupSystemDCredentials(target, credentialCtx)
		return nil
	}

	if err := dm.releaseTarget(target, volumeID, credentialCtx); err != nil {
		return err
	}

	// This target may still have V1 (systemd) credential files even though it didn't take the V1 branch
	// above: a dead V1 mount fails the check (statx returns ENOTCONN) and can't be told apart from a dead
	// V3 one, and after a node reboot a V1 target is a plain directory or was remounted as V3. The files
	// are named after this pod and volume, so removing them is a no-op for any other target.
	if util.SupportLegacySystemdMounts() {
		dm.cleanupSystemDCredentials(target, credentialCtx)
	}
	return nil
}

// cleanupSystemDCredentials removes the credential files a V1 (systemd) mount of this pod and
// volume wrote in the host plugin dir. Call it only once the target is unmounted. Best effort: the
// unmount already succeeded, so the RPC doesn't fail over leftover credential files.
func (dm *DaemonsetMounter) cleanupSystemDCredentials(target string, credentialCtx credentialprovider.CleanupContext) {
	credentialCtx.SetAsSystemDMountpoint()
	credentialCtx.WritePath = hostPluginDirWithDefault()
	if err := dm.credProvider.Cleanup(credentialCtx); err != nil {
		klog.Errorf("DaemonsetMounter: failed to clean up V1 (systemd) credentials for %s: %v", target, err)
	}
}

// releaseTarget handles the Unmount flow with MountMap refcounting.
func (dm *DaemonsetMounter) releaseTarget(target string, volumeID string, credentialCtx credentialprovider.CleanupContext) error {
	// The periodic cleanup job also deletes entries from the map, so between our
	// Get and our Lock the entry could be deleted/replaced. Re-check after locking
	// that we still hold the map's canonical entry; retry if not.
	var entry *MountEntry
	for {
		entry = dm.mountMap.Get(volumeID)
		if entry == nil {
			// No entry means this volume is not tracked (e.g., after CSI node restart without
			// successful RebuildMountMap recovery, or after the periodic cleanup tore down a dead
			// source). Unmount the target in case a bind mount still exists in the kernel mount
			// table. Return a failure so kubelet retries: it can't tell the target is still mounted.
			klog.V(4).Infof("DaemonsetMounter: no mount map entry for volume %s, unmounting %s if mounted", volumeID, target)
			if err := dm.unmountIfMounted(target); err != nil {
				return fmt.Errorf("failed to unmount bind mount at %q: %w", target, err)
			}
			dm.deadTargets.forget(target)
			return nil
		}
		entry.mu.Lock()
		if dm.mountMap.Get(volumeID) == entry {
			break
		}
		entry.mu.Unlock() // orphaned entry (deleted by concurrent unmount/cleanup), retry
	}
	defer entry.mu.Unlock()

	if entry.Params.VolumeHandle != "" && entry.Params.VolumeHandle != credentialCtx.VolumeID {
		return fmt.Errorf("target %q is not a target of volume %q", target, credentialCtx.VolumeID)
	}

	// Unmount the bind mount at target.
	if err := dm.unmountIfMounted(target); err != nil {
		return fmt.Errorf("failed to unmount bind mount at %q: %w", target, err)
	}
	dm.deadTargets.forget(target)

	// Remove target from entry.
	for i, t := range entry.Targets {
		if t == target {
			entry.Targets = append(entry.Targets[:i], entry.Targets[i+1:]...)
			entry.RefCount--
			break
		}
	}

	if entry.RefCount == 0 {
		// Last consumer: clean up all mount resources.
		klog.V(4).Infof("DaemonsetMounter: last consumer for volume %s, cleaning up mount", volumeID)

		if err := dm.cleanupMount(entry, credentialCtx); err != nil {
			klog.Errorf("DaemonsetMounter: %v (will retry on next unmount attempt)", err)
			// Don't remove meta or map entry — leave for retry/background cleanup.
		} else {
			// All resources confirmed cleaned — safe to remove bookkeeping and hand the UID back.
			dm.forgetMount(volumeID, entry)
		}
	}

	klog.V(4).Infof("DaemonsetMounter: volume %s unmounted from %s", volumeID, target)
	return nil
}

// StartPeriodicCleanup runs CleanupOrphans on a ticker until stopCh is closed.
//
// It's a safety net for when inline cleanup and startup cleanup miss resources orphaned while the driver keeps running with no operation touching a volume
// e.g. a cleanup that failed at refcount 0, or a source mount left dead after a Mountpoint Runner Pod crash.
func (dm *DaemonsetMounter) StartPeriodicCleanup(stopCh <-chan struct{}) {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			dm.CleanupOrphans()
		}
	}
}

// For each entry, under the entry's lock:
//   - if the source mount is unhealthy, tear it down;
//   - otherwise reconcile the refcount against the live bind mounts, and if it drops
//     to zero, tear it down.
func (dm *DaemonsetMounter) CleanupOrphans() {
	dm.deadTargets.pruneMissing()
	dm.mountMap.Range(func(volumeID string, entry *MountEntry) bool {
		dm.cleanupEntry(volumeID, entry)
		return true
	})
}

// cleanupEntry reconciles and, if needed, tears down a single mount entry.
func (dm *DaemonsetMounter) cleanupEntry(volumeID string, entry *MountEntry) {
	entry.mu.Lock()
	defer entry.mu.Unlock()

	// A concurrent unmount may have deleted this entry between the Range read and
	// the lock. Confirm the map still points to this exact entry; if not, skip it.
	if dm.mountMap.Get(volumeID) != entry {
		return
	}

	// An empty SourcePath means GetOrCreate inserted a blank entry that has not been
	// given a mount yet (mid-creation). Nothing to clean, so leave it.
	if entry.SourcePath == "" {
		return
	}

	mountInfos, err := dm.mountInfoProviderWithDefault()
	if err != nil {
		klog.Errorf("DaemonsetMounter: cleanup: failed to read mount table for volume %s: %v", volumeID, err)
		return
	}

	sourceMI := findMountByPath(mountInfos, entry.SourcePath)
	if sourceMI == nil {
		// Source is gone from the mount table — no bind mounts can reference it, so
		// it's a true orphan (e.g. a crash between writing meta and creating the mount).
		klog.V(2).Infof("DaemonsetMounter: cleanup: source %s for volume %s not in mount table, cleaning up", entry.SourcePath, volumeID)
		if err := dm.teardownEntry(volumeID, entry, credentialprovider.CleanupContext{VolumeID: volumeID}); err != nil {
			klog.Errorf("DaemonsetMounter: cleanup for volume %s: %v (will retry next tick)", volumeID, err)
		}
		return
	}

	// Being in the mount table doesn't mean the source still works — a crashed Mountpoint Runner leaves
	// a dead FUSE mount that lingers but errors on every I/O. So we probe it (with a timeout so
	// a frozen daemon can't stall the pass). If it's dead, tear it down and reclaim its resources;
	// if we can't tell, leave it alone rather than risk destroying a source still serving a workload.
	ctx, cancel := context.WithTimeout(context.Background(), cleanupHealthCheckTimeout)
	healthy, healthErr := dm.IsSourceHealthy(ctx, entry.SourcePath)
	cancel()
	switch {
	case healthErr != nil:
		klog.Errorf("DaemonsetMounter: cleanup: source health unknown for volume %s (%v), leaving intact", volumeID, healthErr)
		return
	case !healthy:
		klog.V(2).Infof("DaemonsetMounter: cleanup: source %s for volume %s is dead, cleaning up", entry.SourcePath, volumeID)
		if err := dm.teardownEntry(volumeID, entry, credentialprovider.CleanupContext{VolumeID: volumeID}); err != nil {
			klog.Errorf("DaemonsetMounter: cleanup for volume %s: %v (will retry next tick)", volumeID, err)
		}
		return
	}

	liveTargets := findBindMountTargets(mountInfos, deviceID(sourceMI), entry.SourcePath)

	// Sync targets and refcount to the kernel mount table (the source of truth for who is actually bind-mounted).
	entry.Targets = liveTargets
	entry.RefCount = len(liveTargets)

	// If the kernel shows zero bind mounts on this source, nobody's using it — tear it down.
	if len(liveTargets) == 0 {
		klog.V(2).Infof("DaemonsetMounter: cleanup: volume %s has no remaining consumers, cleaning up", volumeID)
		if err := dm.teardownEntry(volumeID, entry, credentialprovider.CleanupContext{VolumeID: volumeID}); err != nil {
			klog.Errorf("DaemonsetMounter: cleanup for volume %s: %v (will retry next tick)", volumeID, err)
		}
		return
	}

	// Source still in use — leave it. Logged (V4) so a healthy-volume pass is observable.
	klog.V(4).Infof("DaemonsetMounter: cleanup: volume %s healthy with %d live consumer(s), leaving intact", volumeID, len(liveTargets))
}

// teardownEntry runs cleanupMount and, only on success, drops the mount's bookkeeping. An error means
// the cleanup did not finish, so the meta file, the UID and the entry are all kept for a later pass
// to retry. Caller must hold entry.mu.
func (dm *DaemonsetMounter) teardownEntry(volumeID string, entry *MountEntry,
	cleanupCtx credentialprovider.CleanupContext) error {

	if err := dm.cleanupMount(entry, cleanupCtx); err != nil {
		return err
	}
	dm.forgetMount(volumeID, entry)
	return nil
}

// forgetMount discards a mount's records once [DaemonsetMounter.cleanupMount] has confirmed its
// resources are gone: the meta file, then the UID, then the in-memory entry.
//
// The meta file goes first because it is the only durable record of the UID and the volumeHandle. A
// failed removal keeps both the UID and the entry, so the periodic cleanup retries. Caller must hold
// entry.mu.
func (dm *DaemonsetMounter) forgetMount(volumeID string, entry *MountEntry) {
	if err := RemoveMeta(dm.kubeletPath, volumeID); err != nil {
		klog.Errorf("DaemonsetMounter: %v for volume %s, keeping in-memory tracking (will retry next cleanup)",
			err, volumeID)
		return
	}
	dm.uidAllocator.Release(entry.Uid)
	dm.mountMap.Delete(volumeID)
}

// GetErrorFileName returns the error file name for a given volume ID.
func GetErrorFileName(volumeID string) string {
	return mountoptions.ErrorFileName(volumeID)
}

// cleanupMount removes all resources associated with a mount entry.
// Returns nil only when ALL resources are confirmed absent (deleted or already gone).
// Safe to call multiple times (idempotent). Caller must hold entry.mu if entry is in the map.
func (dm *DaemonsetMounter) cleanupMount(entry *MountEntry, credentialCtx credentialprovider.CleanupContext) error {
	var errs []error

	// Clean credential files and error file (both live in commDir)
	if entry.CommDir != "" {
		if err := dm.cleanupCredentials(entry.CommDir, entry.VolumeID, credentialCtx); err != nil {
			klog.Errorf("DaemonsetMounter: cleanup credentials for volume %s: %v", entry.VolumeID, err)
			errs = append(errs, err)
		}
		// A Mountpoint that died after its mount succeeded left this file, and nothing else reads it.
		errFile := filepath.Join(entry.CommDir, GetErrorFileName(entry.VolumeID))
		reason, found, err := consumeErrorFile(errFile)
		if found {
			klog.Errorf("DaemonsetMounter: volume %s: %s. %s", entry.VolumeID, reason, dm.helpMessageForGettingMountpointRunnerLogs(entry.CommDir, entry.VolumeID))
		}
		if err != nil {
			klog.Errorf("DaemonsetMounter: cleanup error file %s: %v", errFile, err)
			errs = append(errs, err)
		}
	}

	// Unmount FUSE source (causes mount-s3 to exit via kernel FUSE teardown)
	if entry.SourcePath != "" {
		if err := dm.unmountIfMounted(entry.SourcePath); err != nil {
			klog.Errorf("DaemonsetMounter: unmount source %s: %v", entry.SourcePath, err)
			errs = append(errs, err)
		}
		if err := os.Remove(entry.SourcePath); err != nil && !os.IsNotExist(err) {
			klog.Errorf("DaemonsetMounter: remove source dir %s: %v", entry.SourcePath, err)
			errs = append(errs, err)
		}
	}

	// TODO Verify no MP process running

	if len(errs) > 0 {
		return fmt.Errorf("incomplete cleanup for volume %s (%d errors)", entry.VolumeID, len(errs))
	}
	return nil
}

// mountFailedError is the NodePublishVolume error for a mount the Mountpoint Runner reported failed with reason,
// followed by the command that shows this mount's Mountpoint Runner log lines.
func (dm *DaemonsetMounter) mountFailedError(commDir, volumeID, reason string) error {
	reason = strings.TrimRight(reason, ". ")
	if reason == "" {
		reason = "the Mountpoint Runner reported no reason"
	}
	return fmt.Errorf("%s. %s", reason, dm.helpMessageForGettingMountpointRunnerLogs(commDir, volumeID))
}

// helpMessageForGettingMountpointRunnerLogs returns a command that shows this node's Mountpoint log lines for
// volumeID: the Mountpoint Runner prefixes each with `[<volumeID>]`. It names the Mountpoint Runner Pod that owns commDir
// when that is the one discovered, as a label selector would span every node's Mountpoint Runner Pod and show only
// 10 lines of each.
func (dm *DaemonsetMounter) helpMessageForGettingMountpointRunnerLogs(commDir, volumeID string) string {
	if mp := dm.mountpointRunner.Load(); mp != nil && mp.commDir == commDir {
		return dm.helpMessageForGettingLogsOf(mp, volumeID)
	}
	return dm.helpMessageForGettingLogsOf(nil, volumeID)
}

// helpMessageForGettingLogsOf is helpMessageForGettingMountpointRunnerLogs for a known Mountpoint Runner Pod, e.g. the one a
// failed mount used after it was cleared from dm.mountpointRunner. With nil or an unnamed pod it explains how to find it.
func (dm *DaemonsetMounter) helpMessageForGettingLogsOf(mp *mountpointRunnerPod, volumeID string) string {
	logsOf := func(pod string) string {
		return fmt.Sprintf("`kubectl logs %s%s -c %s | grep -F '[%s]'`", namespaceFlag(), pod, mountpointRunnerContainerName, volumeID)
	}
	const previous = " (--previous after a Mountpoint Runner restart)"
	if mp != nil && mp.name != "" {
		return "Logs: " + logsOf(mp.name) + previous
	}
	return dm.helpMessageForCheckingMountpointRunnerPodStatus() + ", then: " + logsOf("<mountpoint-runner-pod>") + previous
}

// helpMessageForGettingNodeLogs returns a command that finds this node's s3-csi-node pod, whose
// s3-plugin container logs failures that happen before a Mountpoint is started.
func (dm *DaemonsetMounter) helpMessageForGettingNodeLogs() string {
	return fmt.Sprintf("You can find this node's s3-csi-node pod by running: `kubectl get pods %s-l app=s3-csi-node --field-selector spec.nodeName=%s`, then see its logs with `kubectl logs %s<pod> -c s3-plugin`",
		namespaceFlag(), dm.nodeID, namespaceFlag())
}

// helpMessageForCheckingMountpointRunnerPodStatus returns a command that shows this node's Mountpoint Runner Pod, and what to look for.
func (dm *DaemonsetMounter) helpMessageForCheckingMountpointRunnerPodStatus() string {
	return fmt.Sprintf("You can check this node's Mountpoint Runner Pod by running: `kubectl get pods %s-l %s --field-selector spec.nodeName=%s`. "+
		"A Pending one shows why in `kubectl describe pod`, for example not enough free memory or CPU on the node for its resources.requests. "+
		"More than one on a node means it matches both the top-level node values and an additionalDaemonSets entry, or two entries",
		namespaceFlag(), mountpointRunnerPodLabel, dm.nodeID)
}

// namespaceFlag is the `-n <namespace> ` of the Mountpoint Runner Pods, or "" if unknown.
func namespaceFlag() string {
	if mountpointRunnerNamespace == "" {
		return ""
	}
	return "-n " + mountpointRunnerNamespace + " "
}

// requestRediscovery wakes StartCommDirWatch to look for the Mountpoint Runner now, unless a wake-up is already pending.
func (dm *DaemonsetMounter) requestRediscovery() {
	select {
	case dm.rediscoverCh <- struct{}{}:
	default:
	}
}

// IsMountPoint returns whether the given target is a Mountpoint mount.
func (dm *DaemonsetMounter) IsMountPoint(target string) (bool, error) {
	return dm.mount.CheckMountpoint(target)
}

// IsSourceHealthy checks if the FUSE mount at sourcePath is alive and serving.
// Runs the check in a goroutine bounded by ctx to avoid blocking forever if
// the FUSE daemon is alive but not reading from the fd (frozen).
//
// Uses [mpmounter.Mounter.IsHealthyMountpoint] which returns:
//   - (true, nil):             healthy — live Mountpoint daemon confirmed via IO.
//   - (false, ErrMountAbsent): path absent or not a Mountpoint mount.
//   - (false, nil):            dead/corrupted daemon (ENOTCONN, ESTALE, EIO).
//   - (false, err):            UNKNOWN — transient error; callers MUST NOT treat as dead.
//
// For the source, "absent" means the mount is dead — so ErrMountAbsent is folded into
// (false, nil). Callers get the original three-way contract: healthy / dead / unknown.
func (dm *DaemonsetMounter) IsSourceHealthy(ctx context.Context, sourcePath string) (bool, error) {
	type result struct {
		healthy bool
		err     error
	}
	ch := make(chan result, 1)
	go func() {
		healthy, err := dm.mount.IsHealthyMountpoint(sourcePath)
		if errors.Is(err, mpmounter.ErrMountAbsent) {
			ch <- result{false, nil} // absent source = dead
			return
		}
		ch <- result{healthy, err}
	}()
	select {
	case r := <-ch:
		return r.healthy, r.err
	case <-ctx.Done():
		klog.V(2).Infof("DaemonsetMounter: IsSourceHealthy timed out for %s, treating as unknown", sourcePath)
		return false, ctx.Err()
	}
}

// TargetState represents the health/mount state of a workload target path.
type TargetState int

const (
	// TargetAbsent means the target is not mounted (fresh mount, proceed).
	TargetAbsent TargetState = iota
	// TargetHealthy means the target is mounted and the FUSE daemon is alive.
	TargetHealthy
	// TargetDead means the target is mounted but the FUSE daemon is dead/corrupted.
	TargetDead
)

// CheckTargetState checks if the workload's bind-mount target is a live Mountpoint mount.
// Callers interpret:
//   - (TargetAbsent, nil):  target is absent/fresh — proceed with mount.
//   - (TargetHealthy, nil): target is healthy and mounted (republish/legacy).
//   - (TargetDead, nil):    target mount is dead/corrupted — do NOT proceed (Mount returns Aborted the first time, then a Warning and success).
//   - (_, err):             UNKNOWN — let kubelet retry.
func (dm *DaemonsetMounter) CheckTargetState(ctx context.Context, target string) (TargetState, error) {
	type result struct {
		state TargetState
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		healthy, err := dm.mount.IsHealthyMountpoint(target)
		if errors.Is(err, mpmounter.ErrMountAbsent) {
			ch <- result{TargetAbsent, nil}
			return
		}
		if err != nil {
			ch <- result{TargetDead, err} // transient/unknown error
			return
		}
		if healthy {
			ch <- result{TargetHealthy, nil}
		} else {
			ch <- result{TargetDead, nil}
		}
	}()
	select {
	case r := <-ch:
		return r.state, r.err
	case <-ctx.Done():
		klog.V(2).Infof("DaemonsetMounter: CheckTargetState timed out for %s, treating as unknown", target)
		return TargetDead, ctx.Err()
	}
}

// BindMount performs a bind mount from source to target, creating the target directory if needed.
func (dm *DaemonsetMounter) BindMount(source, target string) error {
	if err := os.MkdirAll(target, targetDirPerm); err != nil {
		return fmt.Errorf("failed to create bind mount target directory %q: %w", target, err)
	}
	if err := dm.bindMountSyscallWithDefault(source, target); err != nil {
		return fmt.Errorf("failed to bind mount %q → %q: %w", source, target, err)
	}
	klog.V(4).Infof("DaemonsetMounter: bind mounted %s → %s", source, target)
	return nil
}

// bindMountSyscallWithDefault delegates to bindMountSyscall if set, or falls back to dm.mount.BindMount.
func (dm *DaemonsetMounter) bindMountSyscallWithDefault(source, target string) error {
	if dm.bindMountSyscall != nil {
		return dm.bindMountSyscall(source, target)
	}
	return dm.mount.BindMount(source, target)
}
func (dm *DaemonsetMounter) closeFUSEDevFD(fd int) {
	if err := mpmounter.CloseFD(fd); err != nil {
		klog.V(4).Infof("DaemonsetMounter: failed to close /dev/fuse fd %d: %v", fd, err)
	}
}

// mountSyscallWithDefault delegates to mountSyscall if set, or falls back to dm.mount.Mount.
func (dm *DaemonsetMounter) mountSyscallWithDefault(target string, opts mpmounter.MountOptions) (int, error) {
	if dm.mountSyscall != nil {
		return dm.mountSyscall(target, opts)
	}
	return dm.mount.Mount(target, opts)
}

// unmountIfMounted checks whether the given path is a mountpoint and only issues an unmount
// if it is currently mounted. This avoids errors from old util-linux versions that return
// EINVAL when unmounting a path that is not a mount point.
// Returns nil if the path is not mounted (intent already satisfied).
func (dm *DaemonsetMounter) unmountIfMounted(target string) error {
	isMounted, err := dm.mount.IsMountPoint(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // path doesn't exist — nothing to unmount
		}
		// IsMountPoint can return corrupted mount errors; attempt unmount anyway.
		klog.V(4).Infof("DaemonsetMounter: mount check for %s returned error, attempting unmount: %v", target, err)
	} else if !isMounted {
		return nil // not in mount table — intent already satisfied
	}
	return dm.mount.Unmount(target)
}

// isSystemDMountpoint determines whether the specified target path is a V1 systemd-managed mountpoint.
// A systemd mountpoint has zero bind-mount references to it — systemd mounts directly to the target
// (unlike V2/V3 which bind-mount from a source path, creating references).
func (dm *DaemonsetMounter) isSystemDMountpoint(target string) bool {
	if !util.SupportLegacySystemdMounts() {
		return false
	}

	references, err := dm.mount.FindReferencesToMountpoint(target)
	if err != nil {
		klog.Warningf("DaemonsetMounter: failed to find references to %s for systemd detection: %v", target, err)
		return false
	}

	return len(references) == 0
}

// isV3TrackedTarget reports whether the target is already tracked as a V3 mount in its volume's
// MountMap entry. V3 republishes must skip legacy (V1/V2) detection.
func (dm *DaemonsetMounter) isV3TrackedTarget(volumeID, target string) bool {
	entry := dm.mountMap.Get(volumeID)
	if entry == nil {
		return false
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	return slices.Contains(entry.Targets, target)
}

// isLegacyV2Mount checks whether the target is a legacy V2 (pod-mounter) mount by inspecting
// the kernel mount table. Detection is directory-based and definitive:
//   - V2 sources live under the V2 source dir ("mnt").
//   - V3 sources live under a separate dir ("v3_mnt").
//
// It returns true when the target bind-mounts (same device ID) from a source under the V2 dir.
// Requires SUPPORT_LEGACY_POD_MOUNTS to be enabled.
//
// A non-nil error indicates the mount table could not be read — callers should propagate it so
// kubelet retries, rather than treating it as "not a V2 mount" (which would risk a wrong V3 mount
// attempt over an existing V2 mount).
func (dm *DaemonsetMounter) isLegacyV2Mount(target string) (bool, error) {
	if !util.SupportLegacyPodMounts() {
		return false, nil
	}

	mountInfos, err := dm.mountInfoProviderWithDefault()
	if err != nil {
		return false, fmt.Errorf("failed to read mount table for V2 detection of %s: %w", target, err)
	}

	targetMI := findMountByPath(mountInfos, target)
	if targetMI == nil {
		return false, nil
	}

	targetDevID := deviceID(targetMI)
	// V2 sources live under the legacy "mnt" dir; V3 sources live under the sibling "v3_mnt" dir.
	v2SourceMountDir := SourceMountDir(dm.kubeletPath)

	for i := range mountInfos {
		mi := &mountInfos[i]
		if deviceID(mi) != targetDevID || mi.MountPoint == target {
			continue
		}
		if strings.HasPrefix(mi.MountPoint, v2SourceMountDir) {
			return true, nil
		}
	}

	return false, nil
}

// handleLegacyV2Refresh refreshes credentials for a legacy V2 (pod-mounter) mount.
// pvName is the PersistentVolume name parsed from the target path by the caller.
// It looks up the MountpointS3PodAttachment CR (using the same filter logic as the V2 pod-mounter)
// to find the Mountpoint Pod name and the committed IAM role ARN, then writes refreshed credentials
// to the pod's comm directory.
func (dm *DaemonsetMounter) handleLegacyV2Refresh(ctx context.Context, pvName string, credentialCtx credentialprovider.ProvideContext, fsGroup string) error {
	s3pa, mpPodName, err := dm.findV2S3PodAttachment(ctx, pvName, credentialCtx, fsGroup)
	if err != nil {
		// Transient cache/list failure — return an error so kubelet retries NodePublishVolume,
		// rather than falling through and risking a wrong V3 mount over an existing V2 mount.
		return fmt.Errorf("failed to look up S3PA for V2 mount %s, will retry: %w", credentialCtx.VolumeID, err)
	}
	if s3pa == nil {
		klog.V(2).Infof("DaemonsetMounter: no matching S3PA found for V2 mount %s (workload %s), mount may be draining", credentialCtx.VolumeID, credentialCtx.WorkloadPodID)
		return nil
	}

	// Read from the informer: kubelet republishes every V2 target about once a minute until it drains.
	mpPod, err := dm.legacyPodWatcher.Get(mpPodName)
	if apierrors.IsNotFound(err) {
		klog.V(2).Infof("DaemonsetMounter: V2 Mountpoint Pod %q not found, mount may be draining", mpPodName)
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to get V2 Mountpoint Pod %q for volume %s: %w", mpPodName, credentialCtx.VolumeID, err)
	}

	if mpPod.Status.Phase != corev1.PodRunning {
		klog.V(2).Infof("DaemonsetMounter: V2 Mountpoint Pod %q not running (phase=%s), skipping refresh", mpPodName, mpPod.Status.Phase)
		return nil
	}

	// For pod-level auth, use the committed IAM role ARN from the S3PA CR. The S3PA stores the
	// ARN the pod was started with, which stays consistent for the pod's lifetime even if the
	// ServiceAccount annotation changes.
	if credentialCtx.AuthenticationSource == credentialprovider.AuthenticationSourcePod && s3pa.Spec.WorkloadServiceAccountIAMRoleARN != "" {
		credentialCtx.SetServiceAccountEKSRoleARN(s3pa.Spec.WorkloadServiceAccountIAMRoleARN)
	}

	// Acquire per-pod lock to serialize credential writes to the same Mountpoint Pod.
	unlock := lockMountpointPod(mpPodName)
	defer unlock()

	podPath := filepath.Join(dm.kubeletPath, "pods", string(mpPod.UID))
	credsDir := mppod.PathOnHost(podPath, mppod.KnownPathCredentials)
	if err := os.Mkdir(credsDir, credentialprovider.CredentialDirPerm); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("failed to ensure V2 credential directory %q: %w", credsDir, err)
	}

	credentialCtx.SetAsPodMountpoint()
	credentialCtx.SetMountpointPodID(string(mpPod.UID))
	credentialCtx.SetWriteAndEnvPath(credsDir, mppod.PathInsideMountpointPod(mppod.KnownPathCredentials))

	if _, _, err := dm.credProvider.Provide(ctx, credentialCtx); err != nil {
		return fmt.Errorf("failed to refresh V2 credentials for pod %s: %w", mpPodName, err)
	}

	klog.Infof("DaemonsetMounter: refreshed V2 credentials for Mountpoint Pod %s (volume %s)", mpPodName, credentialCtx.VolumeID)
	return nil
}

// findV2S3PodAttachment locates the MountpointS3PodAttachment CR for this workload using the same
// field-filter logic as the V2 pod-mounter, then matches by workload pod UID. It returns the S3PA,
// the Mountpoint Pod name, and whether a match was found.
//
// A non-nil error indicates a transient failure listing the S3PA cache — callers should propagate it
// so kubelet retries, rather than treating it as "no V2 mount" (which would risk a wrong V3 mount
// attempt over an existing V2 mount).
// A nil S3PA with a nil error means no matching S3PA was found (mount may be draining).
func (dm *DaemonsetMounter) findV2S3PodAttachment(ctx context.Context, pvName string, credentialCtx credentialprovider.ProvideContext, fsGroup string) (*crdv2.MountpointS3PodAttachment, string, error) {
	if dm.s3paCache == nil {
		return nil, "", nil
	}

	// Same filters as V2's getS3PodAttachmentWithRetry, in
	// https://github.com/awslabs/mountpoint-s3-csi-driver/blob/v2/pkg/driver/node/mounter/pod_mounter.go.
	// FieldMountOptions is intentionally excluded (mutable); the workload pod UID match below disambiguates.
	// Note: FieldPersistentVolumeName is the PV name (from the target path), while FieldVolumeID
	// is the CSI volume handle (credentialCtx.VolumeID) — these are distinct.
	fieldFilters := client.MatchingFields{
		crdv2.FieldNodeName:             dm.nodeID,
		crdv2.FieldPersistentVolumeName: pvName,
		crdv2.FieldVolumeID:             credentialCtx.VolumeID,
		crdv2.FieldWorkloadFSGroup:      fsGroup,
		crdv2.FieldAuthenticationSource: credentialCtx.AuthenticationSource,
	}
	if credentialCtx.AuthenticationSource == credentialprovider.AuthenticationSourcePod {
		fieldFilters[crdv2.FieldWorkloadNamespace] = credentialCtx.PodNamespace
		fieldFilters[crdv2.FieldWorkloadServiceAccountName] = credentialCtx.ServiceAccountName
	}

	s3paList := &crdv2.MountpointS3PodAttachmentList{}
	if err := dm.s3paCache.List(ctx, s3paList, fieldFilters); err != nil {
		return nil, "", fmt.Errorf("failed to list S3PAs for V2 mount %s: %w", credentialCtx.VolumeID, err)
	}

	for i := range s3paList.Items {
		s3pa := &s3paList.Items[i]
		for mpPodName, attachments := range s3pa.Spec.MountpointS3PodAttachments {
			for _, attachment := range attachments {
				if attachment.WorkloadPodUID == credentialCtx.WorkloadPodID {
					return s3pa, mpPodName, nil
				}
			}
		}
	}

	return nil, "", nil
}

// provideCredentials creates a per-mount credential directory and provisions credentials into it.
func (dm *DaemonsetMounter) provideCredentials(ctx context.Context, commDir, volumeID string, uid uint32, credentialCtx *credentialprovider.ProvideContext) (envprovider.Environment, credentialprovider.AuthenticationSource, error) {
	mountCredDir, err := dm.ensureCredentialsDirOwnedBy(commDir, volumeID, uid)
	if err != nil {
		return nil, "", fmt.Errorf("failed to create credential directory: %w", err)
	}
	credentialCtx.WritePath = mountCredDir
	credentialCtx.EnvPath = filepath.Join("/comm", mountoptions.VolumeKey(volumeID))
	credentialCtx.MountKind = credentialprovider.MountKindDaemonset
	credentialCtx.Uid = uid

	env, authSource, err := dm.credProvider.Provide(ctx, *credentialCtx)
	if err != nil {
		return nil, "", err
	}

	return env, authSource, nil
}

// cleanupCredentials removes the per-mount credential directory.
func (dm *DaemonsetMounter) cleanupCredentials(commDir, volumeID string, cleanupCtx credentialprovider.CleanupContext) error {
	mountCredDir := filepath.Join(commDir, mountoptions.VolumeKey(volumeID))
	cleanupCtx.WritePath = mountCredDir
	cleanupCtx.MountKind = credentialprovider.MountKindDaemonset
	if err := dm.credProvider.Cleanup(cleanupCtx); err != nil {
		return err
	}
	if err := os.RemoveAll(mountCredDir); err != nil {
		return err
	}
	return nil
}

// DiscoverMountpointRunner discovers the Mountpoint Runner Pod on this node synchronously with retries.
// It blocks until the Mountpoint Runner Pod is found, ctx is done or the timeout expires.
func (dm *DaemonsetMounter) DiscoverMountpointRunner(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, commDirDiscoveryTimeout)
	defer cancel()

	// 82.5s max (0.5 + 1 + 2 + 4 + 5*15), bounded by commDirDiscoveryTimeout (60s) context.
	backoff := wait.Backoff{
		Duration: 500 * time.Millisecond,
		Factor:   2.0,
		Steps:    20, // i.e. 19 sleeps
		Cap:      5 * time.Second,
	}

	var lastErr error
	err := wait.ExponentialBackoffWithContext(ctx, backoff, func(ctx context.Context) (bool, error) {
		mountpointRunner, err := dm.tryDiscoverMountpointRunner(ctx)
		if err == nil {
			dm.setMountpointRunner(mountpointRunner)
			dm.lastCommDir = mountpointRunner.commDir
			return true, nil
		}
		lastErr = err
		klog.V(4).Infof("DaemonsetMounter: discovery failed: %v", err)
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("%w, check that the Mountpoint Runner Pod is running on this node (last: %w): %w", ErrCommDirDiscoveryFailed, lastErr, err)
	}
	return nil
}

// StartCommDirWatch runs a background health-check loop that periodically verifies
// the comm dir socket is healthy and re-discovers it on staleness (e.g. Mountpoint Runner Pod
// restart), or discovers it if there was none at startup. Also wakes immediately when
// Mount signals staleness, or needs a Mountpoint Runner that isn't there, via rediscoverCh.
func (dm *DaemonsetMounter) StartCommDirWatch(stopCh <-chan struct{}) {
	ticker := time.NewTicker(commDirCheckInterval)
	defer ticker.Stop()
	podCheck := time.NewTicker(mountpointRunnerPodCheckInterval)
	defer podCheck.Stop()

	// missingSince is when the Mountpoint Runner was last found missing, zero while it is healthy.
	var missingSince time.Time
	if dm.mountpointRunner.Load() == nil {
		missingSince = time.Now()
		ticker.Reset(commDirStaleCheckInterval)
	}
	for {
		select {
		case <-stopCh:
			return
		case <-podCheck.C:
			dm.checkForMultipleMountpointRunnerPods()
			continue
		case <-ticker.C:
		case <-dm.rediscoverCh:
		}
		// Polls faster when comm dir is stale
		if dm.checkCommDir() {
			ticker.Reset(commDirCheckInterval)
			missingSince = time.Time{}
		} else {
			if missingSince.IsZero() {
				missingSince = time.Now()
			}
			ticker.Reset(staleCheckInterval(time.Since(missingSince)))
		}
		dm.warnIfVolumeLimitStale()
	}
}

// staleCheckInterval is how soon to look again for a Mountpoint Runner that has been missing for `missing`.
func staleCheckInterval(missing time.Duration) time.Duration {
	if missing < commDirFastStaleCheckWindow {
		return commDirStaleCheckInterval
	}
	return commDirSlowStaleCheckInterval
}

// checkCommDir verifies the socket exists and re-discovers if stale.
// Returns true if comm dir is healthy after the check.
func (dm *DaemonsetMounter) checkCommDir() bool {
	if mountpointRunner := dm.mountpointRunner.Load(); mountpointRunner != nil {
		sockPath := filepath.Join(mountpointRunner.commDir, MountSockName)
		if _, err := os.Stat(sockPath); err == nil {
			return true
		}
		klog.V(2).Infof("DaemonsetMounter: socket gone, re-discovering")
		dm.setMountpointRunner(nil)
	}

	ctx, cancel := context.WithTimeout(context.Background(), commDirRediscoveryTimeout)
	defer cancel()
	mountpointRunner, err := dm.tryDiscoverMountpointRunner(ctx)
	if err != nil {
		klog.V(4).Infof("DaemonsetMounter: rediscovery failed: %v", err)
		return false
	}
	dm.setMountpointRunner(mountpointRunner)
	dm.lastCommDir = mountpointRunner.commDir
	klog.V(2).Infof("DaemonsetMounter: re-discovered Mountpoint Runner Pod: %s", mountpointRunner.commDir)
	return true
}

// How to fix a node that more than one pair matches. Keep the pair whose Mountpoint Runner serves the node's mounts: removing
// the others needs no drain, since their Mountpoint Runners serve nothing.
const (
	keepPairAdvice = "keep the values that place it on this node and change the others' node.nodeSelector or node.affinity " +
		"(top-level, or additionalDaemonSets.<name>.node), so only those match this node"
	onePairAdvice = "change node.nodeSelector or node.affinity (top-level, or additionalDaemonSets.<name>.node), " +
		"so only the top-level values or one entry match it"
)

// checkForMultipleMountpointRunnerPods logs an error if more than one Mountpoint Runner Pod is running on this node, and keeps the Mountpoint Runner it has.
func (dm *DaemonsetMounter) checkForMultipleMountpointRunnerPods() {
	ctx, cancel := context.WithTimeout(context.Background(), commDirRediscoveryTimeout)
	defer cancel()
	running, err := dm.runningMountpointRunnerPods(ctx)
	if !errors.Is(err, ErrMultipleMountpointRunnerPods) {
		return
	}
	var inUse *corev1.Pod
	if m := dm.mountpointRunner.Load(); m != nil {
		inUse = dm.podWithCommDir(running, m.commDir)
	}
	if inUse == nil {
		klog.Errorf("DaemonsetMounter: %v. None of them holds this node's mounts, so new S3 mounts on it fail until only one runs; %s", err, onePairAdvice)
		return
	}
	klog.Errorf("DaemonsetMounter: %v. Mounts on this node keep using %s; %s", err, inUse.Name, keepPairAdvice)
}

// GetCommDir returns the discovered Mountpoint Runner Pod's comm dir, or "" if there is none. Exported for testing.
func (dm *DaemonsetMounter) GetCommDir() string {
	mountpointRunner := dm.mountpointRunner.Load()
	if mountpointRunner == nil {
		return ""
	}
	return mountpointRunner.commDir
}

// mountInfoProviderWithDefault delegates to mountInfoProvider if set, or falls back to parseMountInfoFromProc.
func (dm *DaemonsetMounter) mountInfoProviderWithDefault() ([]mountutils.MountInfo, error) {
	if dm.mountInfoProvider != nil {
		return dm.mountInfoProvider()
	}
	return parseMountInfoFromProc()
}

// populateEntryFromMeta creates or retrieves the MountMap entry for the given volume
// and fills it from persisted metadata and mount state.
func (dm *DaemonsetMounter) populateEntryFromMeta(meta *MountMeta, sourcePath string, sourceMounted bool, targets []string) {
	entry, _ := dm.mountMap.GetOrCreate(meta.VolumeID)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	entry.SourcePath = sourcePath
	entry.CommDir = meta.CommDir
	entry.Uid = meta.Uid
	entry.Params = MountParams{
		MountOptions:             meta.MountOptions,
		AuthenticationSource:     meta.AuthenticationSource,
		ServiceAccountName:       meta.ServiceAccountName,
		ServiceAccountEKSRoleARN: meta.ServiceAccountEKSRoleARN,
		PodNamespace:             meta.PodNamespace,
		FSGroup:                  meta.FSGroup,
		VolumeHandle:             meta.VolumeHandle,
	}
	entry.RefCount = len(targets)
	entry.Targets = targets
	entry.sourceMounted = sourceMounted
}

// reclaimHandle re-registers a recovered volume's handle in the uniqueness index on restart,
// so duplicates stay rejected. volumeHandle is a required PV field (node.go rejects an empty
// volume ID on mount), so an empty one here means a corrupt or incomplete meta; a conflict means
// two recovered volumes claim the same handle. Both are errors that fail the rebuild.
func (dm *DaemonsetMounter) reclaimHandle(meta *MountMeta) error {
	if meta.VolumeHandle == "" {
		return fmt.Errorf("recovered volume %s has no volumeHandle in meta", meta.VolumeID)
	}
	if err := dm.mountMap.ClaimHandle(meta.VolumeHandle, meta.VolumeID); err != nil {
		return fmt.Errorf("recovering volume %s: %w", meta.VolumeID, err)
	}
	return nil
}

// RebuildMountMap reconstructs the MountMap from disk on driver startup.
// It scans the meta directory for .meta.json files, verifies each source mount
// is still alive via /proc/self/mountinfo, and counts bind mounts (targets) by
// matching device IDs.
//
// Algorithm:
//  1. List all .meta.json files in the plugins/s3.csi.aws.com/meta/ directory
//  2. For each meta file, parse the JSON to get MountMeta
//  3. Scan /proc/self/mountinfo to find the source mount and its device ID
//  4. Count bind mounts sharing that device ID (these are the targets)
//  5. Populate MountMap entries with refcount = number of bind mounts
//
// Entries with dead source mounts are skipped (meta file cleaned up).
func (dm *DaemonsetMounter) RebuildMountMap() error {
	metaDir := filepath.Join(dm.kubeletPath, "plugins", "s3.csi.aws.com", "meta")
	entries, err := os.ReadDir(metaDir)
	if err != nil {
		if os.IsNotExist(err) {
			klog.V(4).Info("MountMap: no meta directory found, starting fresh")
			return nil
		}
		return fmt.Errorf("failed to read meta directory %s: %w", metaDir, err)
	}

	// Parse mount table once
	mountInfos, err := dm.mountInfoProviderWithDefault()
	if err != nil {
		return fmt.Errorf("failed to parse /proc/self/mountinfo: %w", err)
	}

	for _, dirEntry := range entries {
		if !strings.HasSuffix(dirEntry.Name(), ".meta.json") {
			continue
		}

		metaPath := filepath.Join(metaDir, dirEntry.Name())
		meta, err := readMeta(metaPath)
		if err != nil {
			// Fail closed: an unreadable/corrupt meta must abort rebuild (driver.go turns this into
			// a fatal), not be silently skipped — skipping would leak the volume's commDir/credentials
			// with no recovery path.
			return fmt.Errorf("failed to read mount meta %s: %w. "+
				"Drain this node to move workloads elsewhere, then delete this corrupted meta file to allow the node to start", metaPath, err)
		}

		if err := dm.uidAllocator.Reserve(meta.Uid); err != nil {
			klog.Warningf("MountMap: not reserving UID for volume %s: %v", meta.VolumeID, err)
		}

		// Derive SourcePath from VolumeID (not persisted, always computable)
		sourcePath := SourceMountPath(dm.kubeletPath, meta.VolumeID)

		// Find the source mount in mountinfo
		sourceMI := findMountByPath(mountInfos, sourcePath)
		if sourceMI == nil {
			// Source mount is gone — full cleanup of all resources before removing meta.
			klog.V(2).Infof("MountMap: source mount %s for volume %s not found in mount table, cleaning up", sourcePath, meta.VolumeID)
			entry := &MountEntry{
				VolumeID:   meta.VolumeID,
				SourcePath: sourcePath,
				CommDir:    meta.CommDir,
			}
			cleanupCtx := credentialprovider.CleanupContext{VolumeID: meta.VolumeID}
			if cleanErr := dm.cleanupMount(entry, cleanupCtx); cleanErr != nil {
				klog.Errorf("MountMap: cleanup for dead volume %s failed: %v (keeping meta and map entry for retry)", meta.VolumeID, cleanErr)
				// Store entry in the map so future NodePublish or periodic cleanup can
				// retry cleanup using the original commDir where credentials were written.
				// Reserve the handle even for this dead-but-kept entry, so a different PV can't
				// take it and lock this volume out when it recovers (same rule as a live mount).
				if err := dm.reclaimHandle(meta); err != nil {
					return err
				}
				dm.populateEntryFromMeta(meta, sourcePath, false, nil)
				continue
			}
			if err := removeMetaFile(metaPath); err != nil {
				klog.Errorf("MountMap: %v for volume %s, keeping in-memory tracking (will retry next cleanup)", err, meta.VolumeID)
				// Reserve the handle for this kept entry too, as above.
				if err := dm.reclaimHandle(meta); err != nil {
					return err
				}
				dm.populateEntryFromMeta(meta, sourcePath, false, nil)
				continue
			}
			dm.uidAllocator.Release(meta.Uid)
			continue
		}

		// Count bind mounts sharing the same device ID (major:minor)
		targets := findBindMountTargets(mountInfos, deviceID(sourceMI), sourcePath)

		if err := dm.reclaimHandle(meta); err != nil {
			return err
		}
		dm.populateEntryFromMeta(meta, sourcePath, true, targets)

		klog.V(2).Infof("MountMap: recovered volume %s with %d targets from mount table", meta.VolumeID, len(targets))
	}

	return nil
}

// tryDiscoverMountpointRunner performs a single attempt to find the Mountpoint Runner Pod on this node and
// resolve its comm dir, as seen from s3-csi-node, and its cache volume.
// With more than one running Mountpoint Runner Pod, it returns the one in use, or an error if none is.
func (dm *DaemonsetMounter) tryDiscoverMountpointRunner(ctx context.Context) (*mountpointRunnerPod, error) {
	running, err := dm.runningMountpointRunnerPods(ctx)
	if errors.Is(err, ErrMultipleMountpointRunnerPods) {
		var inUse *corev1.Pod
		if dm.lastCommDir == "" {
			// At startup, this node's mounts are the only record of its Mountpoint Runner, and none holds its lock yet.
			inUse = dm.mountpointRunnerInUse(running)
		} else {
			inUse = dm.podWithCommDir(running, dm.lastCommDir)
		}
		if inUse == nil {
			return nil, err
		}
		running = []corev1.Pod{*inUse}
		klog.Errorf("DaemonsetMounter: %v. Using %s; %s", err, running[0].Name, keepPairAdvice)
	} else if err != nil {
		return nil, err
	}
	if len(running) == 0 {
		return nil, fmt.Errorf("%w on node %s", ErrNoRunningMountpointRunnerPod, dm.nodeID)
	}

	mountpointRunner := &mountpointRunnerPod{
		name:        running[0].Name,
		commDir:     dm.commDirOf(running[0]),
		cacheVolume: mountpointRunnerPodCacheVolume(running[0]),
		image:       mountpointRunnerPodImage(running[0]),
		maxVolumes:  mountpointRunnerPodMaxVolumes(running[0]),
	}
	if owner := metav1.GetControllerOf(&running[0]); owner != nil {
		mountpointRunner.daemonSetName = owner.Name
	}

	klog.V(4).Infof("DaemonsetMounter: discovered Mountpoint Runner Pod %s (uid=%s), comm dir: %s, %s, image: %s",
		running[0].Name, running[0].UID, mountpointRunner.commDir, cacheVolumeSummary(mountpointRunner.cacheVolume), mountpointRunner.image)
	if msg := dm.imageMismatchWarning(mountpointRunner); msg != "" {
		klog.Warning(msg)
	}
	return mountpointRunner, nil
}

// mountpointRunnerPodMaxVolumes returns pod's MountpointRunnerMaxVolumesLabel, or -1 if it has no valid one.
func mountpointRunnerPodMaxVolumes(pod corev1.Pod) int64 {
	if n, err := strconv.ParseInt(pod.Labels[MountpointRunnerMaxVolumesLabel], 10, 64); err == nil && n >= 0 {
		return n
	}
	return -1
}

// runningMountpointRunnerPods lists this node's running Mountpoint Runner Pods, with an ErrMultipleMountpointRunnerPods error if there is more than one.
func (dm *DaemonsetMounter) runningMountpointRunnerPods(ctx context.Context) ([]corev1.Pod, error) {
	pods, err := dm.clientset.CoreV1().Pods(mountpointRunnerNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: mountpointRunnerPodLabel,
		FieldSelector: "spec.nodeName=" + dm.nodeID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list Mountpoint Runner Pods on node %s: %w", dm.nodeID, err)
	}

	var running []corev1.Pod
	var names []string
	for _, pod := range pods.Items {
		// A deleting Mountpoint Runner Pod stays Running while its Mountpoints exit, so it would count as another one.
		if pod.Status.Phase == corev1.PodRunning && pod.DeletionTimestamp == nil {
			running = append(running, pod)
			names = append(names, pod.Name)
		}
	}
	if len(running) > 1 {
		return running, fmt.Errorf("%w on node %s (expected exactly 1, got %d: %s)", ErrMultipleMountpointRunnerPods, dm.nodeID, len(running), strings.Join(names, ", "))
	}
	return running, nil
}

// podWithCommDir returns the pod whose comm dir is commDir, or nil if none.
func (dm *DaemonsetMounter) podWithCommDir(pods []corev1.Pod, commDir string) *corev1.Pod {
	for _, pod := range pods {
		if dm.commDirOf(pod) == commDir {
			return &pod
		}
	}
	return nil
}

// mountpointRunnerInUse returns the pod whose comm dir this node's mounts use, or nil if none.
func (dm *DaemonsetMounter) mountpointRunnerInUse(pods []corev1.Pod) *corev1.Pod {
	inUse := map[string]bool{}
	dm.mountMap.Range(func(_ string, entry *MountEntry) bool {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		inUse[entry.CommDir] = true
		return true
	})
	for _, pod := range pods {
		if inUse[dm.commDirOf(pod)] {
			return &pod
		}
	}
	return nil
}

// commDirOf returns the Mountpoint Runner Pod's comm dir as seen from this node pod.
func (dm *DaemonsetMounter) commDirOf(pod corev1.Pod) string {
	return filepath.Join(dm.kubeletPath, "pods", string(pod.UID), "volumes", "kubernetes.io~empty-dir", CommVolumeName)
}

// mountpointRunnerPodImage returns the mountpoint-runner container's `image:`, or "" if the pod has no such container.
func mountpointRunnerPodImage(pod corev1.Pod) string {
	for _, c := range pod.Spec.Containers {
		if c.Name == mountpointRunnerContainerName {
			return c.Image
		}
	}
	return ""
}

// imageMismatchWarning returns a warning naming both images and how to update the Mountpoint Runner if this CSI node and the
// Mountpoint Runner Pod run different images, or "" if they match.
func (dm *DaemonsetMounter) imageMismatchWarning(mountpointRunner *mountpointRunnerPod) string {
	if dm.ownImage == "" || dm.ownImage == mountpointRunner.image {
		return ""
	}
	return fmt.Sprintf("image mismatch on node %[1]s: s3-csi-node runs %[2]q, %[5]s runs %[3]q. "+
		"Mounts are still served. Recycling the node updates the Mountpoint Runner Pod; if that is not feasible, update it in place: "+
		"`kubectl cordon %[1]s`, "+
		"`kubectl drain %[1]s --ignore-daemonsets`, "+
		"`kubectl delete pod -n %[4]s -l app=s3-csi-mountpoint-runner --field-selector spec.nodeName=%[1]s`, "+
		"then `kubectl uncordon %[1]s`. Deleting the Mountpoint Runner Pod without draining the node first breaks all active mounts on it.",
		dm.nodeID, dm.ownImage, mountpointRunner.image, mountpointRunnerNamespace, mountpointRunner.daemonSetName)
}

// waitForMount waits until Mountpoint is serving at target or an error occurs.
func (dm *DaemonsetMounter) waitForMount(parentCtx context.Context, target, volumeID, errFilePath string) error {
	ctx, cancel := context.WithTimeout(parentCtx, mountReadyTimeout)
	defer cancel()

	mountResultCh := make(chan error, 2)

	// Poll for error file
	go func() {
		wait.PollUntilContextCancel(ctx, mountReadyPollInterval, true, func(ctx context.Context) (bool, error) {
			// The Mountpoint Runner writes the file atomically (temporary file and rename), so one that exists is complete;
			// an older Mountpoint Runner that writes it in place can still be read part-written.
			reason, found, err := consumeErrorFile(errFilePath)
			if !found {
				return false, nil
			}
			if err != nil {
				klog.Errorf("DaemonsetMounter: failed to remove error file %s: %v", errFilePath, err)
			}
			mountResultCh <- dm.mountFailedError(filepath.Dir(errFilePath), volumeID, reason)
			return true, nil
		})
	}()

	// Poll for mount readiness
	go func() {
		err := wait.PollUntilContextCancel(ctx, mountReadyPollInterval, true, func(ctx context.Context) (bool, error) {
			isMounted, _ := dm.mount.CheckMountpoint(target)
			return isMounted, nil
		})
		if err != nil {
			mountResultCh <- fmt.Errorf("timed out waiting for Mountpoint to serve mount %s at %s. %s", volumeID, target, dm.helpMessageForGettingMountpointRunnerLogs(filepath.Dir(errFilePath), volumeID))
		} else {
			mountResultCh <- nil
		}
	}()

	return <-mountResultCh
}

func hostPluginDirWithDefault() string {
	hostPluginDir := os.Getenv("HOST_PLUGIN_DIR")
	if hostPluginDir == "" {
		hostPluginDir = "/var/lib/kubelet/plugins/s3.csi.aws.com/"
	}
	return hostPluginDir
}
