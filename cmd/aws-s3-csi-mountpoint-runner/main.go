// `aws-s3-csi-mountpoint-runner` is the entrypoint binary running in the Mountpoint Runner Pods.
// It listens on a Unix domain socket for mount requests from the CSI Driver Node Pod,
// and spawns a Mountpoint process for each request.
//
// Unlike the pod-per-mount architecture (V2), this binary manages multiple Mountpoint processes
// within a single pod. Each mount request produces exactly one Mountpoint child process.
//
// # Protocol
//
// Communication happens over a single Unix domain socket (mount.sock) in the shared comm directory.
// Each mount request is a separate connection to this socket:
//
//  1. The driver connects and sends a JSON-encoded [mountoptions.Options] message along with
//     the FUSE file descriptor via SCM_RIGHTS (Unix domain socket ancillary data).
//  2. The Mountpoint Runner receives the options, spawns a Mountpoint child process with the FUSE fd,
//     and closes the connection.
//  3. If the Mountpoint Runner refuses a request with a valid mount-id, or the Mountpoint process exits with a non-zero
//     code or is killed by a signal, the reason is written to <comm-dir>/<mount-id>.error: the exit code or
//     signal, then the last --stderr-capacity bytes of its stderr. The full stderr is in this container's log,
//     each line prefixed with [<mount-id>], as are the Mountpoint Runner's own lines about the mount. The file is written atomically (temporary file
//     and rename). Nothing is written on clean (zero) exit. The driver returns or logs this file's content, then
//     removes it.
//
// The mount-id (Options.VolumeId) must be unique per active mount (e.g. <WorkloadPodId>-<VolumeId>
// or just <VolumeId> with process sharing). Duplicate mount-ids are rejected, and so is a UID a running Mountpoint holds.
//
// Note: if Mountpoint crashes with non-zero exit after the driver has already completed Unmount,
// a small .error file may be left behind. This is bounded by the number of such rare race
// occurrences and each file is at most a few KB of stderr.
package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"k8s.io/klog/v2"

	utillog "github.com/awslabs/mountpoint-s3-csi-driver/pkg/util/log"
)

var (
	commDir                 = flag.String("comm-dir", "/comm", "Directory for communication socket and error files")
	mountpointBinDir        = flag.String("mountpoint-bin-dir", os.Getenv("MOUNTPOINT_BIN_DIR"), "Directory of mount-s3 binary")
	recvTimeout             = flag.Duration("recv-timeout", 30*time.Second, "Timeout for receiving mount options from a connection")
	stderrCapacity          = flag.Uint("stderr-capacity", 4*1024, "Maximum bytes of a Mountpoint's stderr (its tail) to put in its error file, and so in the NodePublishVolume error; the full stderr is always logged")
	maxVolumesPerNode       = flag.Int64("max-volumes-per-node", 0, "Maximum number of volume slots this container hosts: running Mountpoint processes plus cache directories still being removed. 0 means no cap")
	memoryLimitStrategyFlag = flag.String("memory-limit-strategy", string(memoryLimitEqualSplit),
		"How to size each Mountpoint's --memory-target: \"equalSplit\" to divide this container's memory "+
			"request between max-volumes-per-node Mountpoints, or \"none\" to leave it to the PV mountOptions")
	cacheLimitStrategyFlag = flag.String("cache-limit-strategy", "",
		"How to size each Mountpoint's --max-cache-size when this container has a cache volume: \"equalSplit\" to divide it between "+
			"max-volumes-per-node Mountpoints, or \"none\" to leave it to the PV mountOptions. Unset when it has none")
	cacheMediumFlag = flag.String("cache-medium", "",
		"The cache volume's emptyDir medium; \"Memory\" makes it a tmpfs charged to this container's memory")
	cacheDir = flag.String("cache-dir", "", "The cache volume's mount path, or \"\" when this container has none")
)

const (
	mountSockName = "mount.sock"
	mountpointBin = "mount-s3"

	logStatusInterval = 30 * time.Second
)

func main() {
	utillog.InitKlog()
	flag.Parse()

	memoryLimitStrategy, err := parseMemoryLimitStrategy(*memoryLimitStrategyFlag)
	if err != nil {
		klog.Exitf("Invalid --memory-limit-strategy: %v", err)
	}

	memoryRequestBytes, err := containerMemoryRequestBytes()
	if err != nil {
		klog.Exitf("Invalid memory request: %v", err)
	}
	cacheVolumeBytes, err := cacheCapacityBytes()
	if err != nil {
		klog.Exitf("Invalid cache volume size: %v", err)
	}

	memoryLimit, err := newMemoryLimit(memoryLimitStrategy, memoryRequestBytes,
		tmpfsCacheBytes(*cacheMediumFlag, cacheVolumeBytes), *maxVolumesPerNode)
	if err != nil {
		klog.Exitf("Invalid Mountpoint memory configuration: %v", err)
	}

	// The chart passes --cache-limit-strategy only with a cache volume; without one no mount here caches, so there is nothing to limit.
	cacheLimit := cacheLimit{strategy: cacheLimitNone}
	if *cacheLimitStrategyFlag == "" && (*cacheDir != "" || cacheVolumeBytes > 0 || *cacheMediumFlag != "") {
		klog.Exitf("This container has a cache volume (--cache-dir, %s or --cache-medium is set) but no --cache-limit-strategy", cacheCapacityEnvName)
	}
	if *cacheLimitStrategyFlag != "" {
		cacheLimitStrategy, err := parseCacheLimitStrategy(*cacheLimitStrategyFlag)
		if err != nil {
			klog.Exitf("Invalid --cache-limit-strategy: %v", err)
		}
		cacheLimit, err = newCacheLimit(cacheLimitStrategy, cacheVolumeBytes, *maxVolumesPerNode)
		if err != nil {
			klog.Exitf("Invalid Mountpoint cache configuration: %v", err)
		}
	}

	sockPath := filepath.Join(*commDir, mountSockName)
	mountpointPath := filepath.Join(*mountpointBinDir, mountpointBin)

	pm := NewProcessManager(*commDir, *cacheDir, &defaultProcessRunner{stderrCapacity: *stderrCapacity}, memoryLimit, cacheLimit)
	pm.maxVolumesPerNode = *maxVolumesPerNode

	// Handle shutdown signals: terminate all MP processes gracefully
	stop := make(chan struct{})
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		sig := <-sigCh
		klog.Infof("Received signal %s, closing listener", sig)
		close(stop)
	}()

	// Periodic observability: log number of tracked and actual child processes
	go pm.LogStatusPeriodically(logStatusInterval)

	if err := serve(pm, sockPath, mountpointPath, stop); err != nil {
		klog.Exitf("%v", err)
	}
}

// serve secures and empties the cache volume, handles mount requests on sockPath until stop closes,
// then stops every Mountpoint and empties the cache volume again.
func serve(pm *ProcessManager, sockPath, mountpointPath string, stop <-chan struct{}) error {
	if err := pm.secureCacheVolume(); err != nil {
		return err
	}

	// Clean up cache directories after startup, to remove any leftover cache directories from previous Mountpoint Runner Pod crash.
	if err := pm.emptyCacheVolume(); err != nil {
		// Not fatal, to limit the blast radius of a failed cleanup: each directory left is marked for the cache cleaner, which
		// keeps its UID and volume slot taken while it retries the removal in the background.
		klog.Errorf("Some leftover cache directories remain, marking them for the cache cleaner: %v", err)
		if err := pm.markLeftoverCacheDirs(); err != nil {
			return err
		}
	}
	// Stopped by stop, before pm.Shutdown below waits for it.
	pm.StartCacheCleaner(stop, cacheCleanupInterval)

	// Remove stale socket file if it exists
	os.Remove(sockPath)

	listener, err := net.Listen("unix", sockPath)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", sockPath, err)
	}
	defer listener.Close()

	klog.Infof("Listening on %s, mountpoint binary: %s", sockPath, mountpointPath)

	go func() {
		<-stop
		listener.Close()
	}()

	// Accept loop — sequential, kernel backlog queues concurrent requests
	for {
		conn, err := listener.Accept()
		if err != nil {
			// Check if listener was closed (shutdown)
			if errors.Is(err, net.ErrClosed) {
				klog.Info("Listener closed, exiting accept loop")
				break
			}
			klog.Errorf("Failed to accept connection: %v", err)
			continue
		}

		handleConnection(conn.(*net.UnixConn), mountpointPath, pm, *recvTimeout)
	}

	pm.Shutdown()

	// Cleanup cache directories again before exit.
	// TODO: a large cache may take longer to remove than the default termination grace period, to evaluate and add eviction test with cache.
	// Exit non-zero, so a cache volume the Mountpoint Runner cannot clean shows in the pod's status, not only in a log.
	if err := pm.emptyCacheVolume(); err != nil {
		return fmt.Errorf("some cache directories could not be removed: %w", err)
	}
	return nil
}
