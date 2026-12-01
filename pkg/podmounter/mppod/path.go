package mppod

import (
	"path/filepath"
)

// KnownPathMountExit is the path of mount exit file that's created by CSI Driver Node Pod that indicates
// Mountpoint Pod is no longer needed and can cleany exit.
const KnownPathMountExit = "mount.exit"

// KnownPathCredentials is the base directory for storing credential files.
const KnownPathCredentials = "credentials"

// CommunicationDirName is the name of `emptyDir` volume each Mountpoint Pod will create
// for the communication between Mountpoint Pod and the CSI Driver Node Pod.
// Each Pod will have a different view for the files inside this folder,
// `PathOnHost` and `PathInsideMountpointPod` can be used to obtain a correct path for each.
const CommunicationDirName = "comm"

// LocalCacheDirName is the name and the path of the local cache volume mounted to Mountpoint Pod.
// The controller will create and mount a cache volume with this path and name if its configured,
// and the Mountpoint Pod will detect if the cache folder exists, and if so it will pass it to Mountpoint
// to use as a local cache.
const LocalCacheDirName = "local-cache"

// PathOnHost returns the full path on the host that refers to `path` inside Mountpoint Pod.
// This function should be used in the CSI Driver Node Pod which uses `hostPath` volume to mount kubelet.
func PathOnHost(podPathOnHost string, path ...string) string {
	parts := append([]string{
		podPathOnHost,
		"/volumes/kubernetes.io~empty-dir/",
		CommunicationDirName,
	}, path...)
	return filepath.Join(parts...)
}

// PathInsideMountpointPod returns the full path that refers to `path` inside Mountpoint Pod.
// This function should be used in the Mountpoint Pod.
func PathInsideMountpointPod(path ...string) string {
	parts := append([]string{
		"/",
		CommunicationDirName,
	}, path...)
	return filepath.Join(parts...)
}
