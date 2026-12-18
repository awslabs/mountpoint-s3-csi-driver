// Package mounter provides mount implementations for the CSI driver.
package mounter

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// MountParams captures the parameters that must be identical across all pods sharing a mount.
// If any of these differ between the existing mount and a new share request, sharing is rejected.
type MountParams struct {
	// MountOptions is the sorted list of Mountpoint arguments used for this mount.
	MountOptions []string

	// AuthenticationSource is "driver" or "pod".
	AuthenticationSource string

	// ServiceAccountName is the K8s service account of the pod.
	ServiceAccountName string

	// ServiceAccountEKSRoleARN is the IAM role ARN from the service account's
	// eks.amazonaws.com/role-arn annotation when the volume was first mounted. For pod-level
	// authentication an empty value means EKS Pod Identity; for "driver" it is always empty.
	ServiceAccountEKSRoleARN string

	// PodNamespace is the namespace of the pod.
	PodNamespace string

	// FSGroup is the volume mount group (security context).
	FSGroup string

	// VolumeHandle is the PV's spec.csi.volumeHandle, persisted so the handle index
	// can be rebuilt after a csi-node restart.
	VolumeHandle string
}

// ValidateCompatibility checks whether the new request's params are compatible with the
// existing mount's params. Returns nil if sharing is allowed, or an error describing
// the first incompatibility found.
func (existing *MountParams) ValidateCompatibility(incoming *MountParams) error {
	// The mount map is keyed by PV name, so a PV recreated under the same name with a new volumeHandle
	// finds the old PV's mount. Don't share it, as V2 didn't: its Mountpoint serves the old PV's bucket,
	// and its pods' unpublish would carry the new handle. An empty existing handle is an entry recovered
	// from a meta file written before handles were recorded.
	if existing.VolumeHandle != "" && existing.VolumeHandle != incoming.VolumeHandle {
		return fmt.Errorf("volumeHandle mismatch: existing=%q, incoming=%q. The PersistentVolume was recreated with "+
			"a new volumeHandle while Pods on this node still use the old one, so it mounts here only after they are gone",
			existing.VolumeHandle, incoming.VolumeHandle)
	}
	if !slices.Equal(existing.MountOptions, incoming.MountOptions) {
		return fmt.Errorf("mount options mismatch: existing=%v, incoming=%v",
			existing.MountOptions, incoming.MountOptions)
	}

	if existing.AuthenticationSource != incoming.AuthenticationSource {
		return fmt.Errorf("authenticationSource mismatch: existing=%q, incoming=%q",
			existing.AuthenticationSource, incoming.AuthenticationSource)
	}

	// SA, role ARN, and namespace only matter for pod-level authentication. When auth source is "driver",
	// credentials come from the CSI driver's own service account — the workload pod's namespace and SA are irrelevant.
	// This matches V2 PodMounter behavior (see buildFieldFilters in
	// cmd/aws-s3-csi-controller/csicontroller/reconciler.go at v2.9.2).
	if existing.AuthenticationSource == "pod" {
		if existing.PodNamespace != incoming.PodNamespace {
			return fmt.Errorf("podNamespace mismatch: existing=%q, incoming=%q",
				existing.PodNamespace, incoming.PodNamespace)
		}

		if existing.ServiceAccountName != incoming.ServiceAccountName {
			return fmt.Errorf("serviceAccountName mismatch: existing=%q, incoming=%q",
				existing.ServiceAccountName, incoming.ServiceAccountName)
		}

		// Only the role can differ for the same service account: its annotation changed after the volume
		// was mounted on this node (an empty ARN means EKS Pod Identity).
		if existing.ServiceAccountEKSRoleARN != incoming.ServiceAccountEKSRoleARN {
			return fmt.Errorf("serviceAccountEKSRoleARN mismatch: existing=%s, incoming=%s. "+
				"The volume is mounted on this node with the IAM role the service account had then, so it mounts "+
				"with the new role only after every pod using it on this node is gone",
				describeRoleARN(existing.ServiceAccountEKSRoleARN), describeRoleARN(incoming.ServiceAccountEKSRoleARN))
		}
	}

	if existing.FSGroup != incoming.FSGroup {
		return fmt.Errorf("fsGroup (security context) mismatch: existing=%q, incoming=%q",
			existing.FSGroup, incoming.FSGroup)
	}

	return nil
}

// describeRoleARN renders a pod-level role ARN for an error message: quoted, or "EKS Pod Identity"
// for an empty one, which is what an empty ARN means for pod-level authentication.
func describeRoleARN(roleARN string) string {
	if roleARN == "" {
		return "EKS Pod Identity"
	}
	return fmt.Sprintf("%q", roleARN)
}

// String returns a human-readable summary of the params for logging.
func (p *MountParams) String() string {
	return fmt.Sprintf("{auth=%s, sa=%s, roleARN=%s, ns=%s, fsGroup=%s, opts=[%s]}",
		p.AuthenticationSource, p.ServiceAccountName, p.ServiceAccountEKSRoleARN,
		p.PodNamespace, p.FSGroup, strings.Join(p.MountOptions, ", "))
}

// MountEntry tracks a shared source mount and the set of bind-mount targets referencing it.
// The embedded mutex provides per-PV locking — callers hold entry.mu during multi-step
// operations (health check → validate → bind mount → add target).
type MountEntry struct {
	mu sync.Mutex // per-PV lock, held during mount/unmount operations

	// SourcePath is the path where the FUSE mount lives (one Mountpoint process).
	SourcePath string

	// VolumeID is the PV name, used as the sharing key, credential directory name,
	// error file name, and mount identifier when communicating with the secondary daemonset.
	VolumeID string

	// CommDir is the comm directory path at the time this mount was created.
	// Cleanup uses this to ensure resources are cleaned in the same location where they were
	// provisioned, avoiding mismatches if the mounter pod restarts between mount and unmount.
	CommDir string

	// Params records the mount parameters for validation of subsequent share requests.
	Params MountParams

	// Uid is the UID and GID this mount's Mountpoint process runs as, isolating it from every other
	// mount on the node. Allocated on a fresh mount and released only once all of the mount's
	// resources are confirmed gone.
	Uid uint32

	// RefCount is the number of pods currently using this mount via bind mounts.
	// Invariant: RefCount == len(Targets) when entry.mu is not held.
	RefCount int

	// Targets is the set of active per-pod bind-mount target paths.
	Targets []string

	// sourceMounted is true once the FUSE source mount exists and is serving.
	// Used to distinguish between a placeholder (LoadOrStore created) and a populated entry.
	sourceMounted bool
}

// MountMap is a lock-free map tracking active source mounts keyed by volume ID.
// Uses sync.Map for zero-contention concurrent access across different volumes.
// Per-PV locking is achieved by locking entry.mu on the MountEntry itself.
type MountMap struct {
	entries sync.Map // map[volumeID]*MountEntry

	// handles indexes volumeHandle -> volumeID (PV name). Guarded by mu; a whole-map
	// lock is fine as NodePublishVolume is infrequent.
	mu      sync.Mutex
	handles map[string]string
}

// NewMountMap creates a new empty MountMap.
func NewMountMap() *MountMap {
	return &MountMap{handles: make(map[string]string)}
}

// ClaimHandle records that volumeID (a PV name) uses volumeHandle on this node, erroring if a
// different PV already holds it. Kubernetes identifies a CSI volume by its handle, so two PVs
// sharing one on a node collide. Idempotent for the same PV (republish / pod-sharing).
func (m *MountMap) ClaimHandle(volumeHandle, volumeID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if owner, ok := m.handles[volumeHandle]; ok && owner != volumeID {
		return fmt.Errorf("volumeHandle %q is already used on this node by PersistentVolume %q; volumeHandles must be unique per PV", volumeHandle, owner)
	}
	m.handles[volumeHandle] = volumeID
	return nil
}

// GetOrCreate returns the existing entry for volumeID, or creates a new unmounted one.
// The caller must lock the returned entry before using it.
// The bool indicates whether the entry already existed (true) or was just created (false).
func (m *MountMap) GetOrCreate(volumeID string) (*MountEntry, bool) {
	entry := &MountEntry{VolumeID: volumeID}
	actual, loaded := m.entries.LoadOrStore(volumeID, entry)
	return actual.(*MountEntry), loaded
}

// Get returns the mount entry for the given volume ID, or nil if not found.
func (m *MountMap) Get(volumeID string) *MountEntry {
	val, ok := m.entries.Load(volumeID)
	if !ok {
		return nil
	}
	return val.(*MountEntry)
}

// Delete removes the entry for the given volume ID from the map.
func (m *MountMap) Delete(volumeID string) {
	m.entries.Delete(volumeID)

	// Release any volumeHandle this volume claimed so it can be reused once the mount is gone.
	m.mu.Lock()
	defer m.mu.Unlock()
	for handle, owner := range m.handles {
		if owner == volumeID {
			delete(m.handles, handle)
		}
	}
}

// Range iterates every entry in the map, letting the cleanup job loop over every
// tracked mount. Return false from fn to stop early.
// Note: the entry pointer may change under a concurrent mount/unmount, so callers
// must still lock it and re-check before acting.
func (m *MountMap) Range(fn func(volumeID string, entry *MountEntry) bool) {
	m.entries.Range(func(k, v any) bool {
		return fn(k.(string), v.(*MountEntry))
	})
}

// V3SourceMountDirName is the name of the V3 (daemonset-mounter) source mount directory.
// V3 uses "v3_mnt" to keep its source mounts separate from V2 (pod-mounter) mounts which
// live under "mnt". This separation lets the V2->V3 upgrade path definitively distinguish
// legacy V2 mounts (under "mnt", leaf = mounter pod name) from V3 mounts (under "v3_mnt",
// leaf = volumeID) purely by directory, with no naming heuristic.
const V3SourceMountDirName = "v3_mnt"

// V3SourceMountDir returns the V3 source mount base directory (".../plugins/s3.csi.aws.com/v3_mnt").
func V3SourceMountDir(kubeletPath string) string {
	return filepath.Join(kubeletPath, "plugins", "s3.csi.aws.com", V3SourceMountDirName)
}

// SourceMountPath returns the V3 source mount directory for a given volume.
// This path is stable across pod lifecycles — it's keyed by volume, not pod.
func SourceMountPath(kubeletPath, volumeID string) string {
	return filepath.Join(V3SourceMountDir(kubeletPath), volumeID)
}
