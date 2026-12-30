package csicontroller

import (
	"os"
	"runtime/debug"
	"strconv"

	"github.com/go-logr/logr"
)

// memoryLimitRatio is the share of the container's memory limit that we set as the Go runtime's soft memory limit.
// The rest covers memory that the container's limit counts but the Go runtime's limit doesn't, and gives the
// garbage collector room to catch up before the container is OOM-killed.
const memoryLimitRatio = 0.9

// SetMemoryLimit sets the Go runtime's soft memory limit to [memoryLimitRatio] of the container's memory limit,
// which the `MEMORY_LIMIT` environment variable gives in bytes. It does nothing if `GOMEMLIMIT` is set, as the Go
// runtime already uses that, or if `MEMORY_LIMIT` isn't set.
//
// Without a soft memory limit, the Go runtime lets the heap grow to about twice its live size before collecting
// garbage (with the default `GOGC=100`). The controller caches every Pod in the cluster, so a burst of Pod events
// can push it past its container's memory limit even when its live data fits. With a soft memory limit, the
// garbage collector runs more often as the heap gets close to the limit.
func SetMemoryLimit(log logr.Logger) {
	limit, ok := memoryLimit(os.Getenv("GOMEMLIMIT"), os.Getenv("MEMORY_LIMIT"))
	if !ok {
		return
	}
	debug.SetMemoryLimit(limit)
	log.Info("Set the Go runtime's soft memory limit from the container's memory limit", "bytes", limit)
}

// memoryLimit returns the soft memory limit to set for the given `GOMEMLIMIT` and `MEMORY_LIMIT` values, and
// whether to set one.
func memoryLimit(goMemLimit, containerMemoryLimit string) (int64, bool) {
	if goMemLimit != "" || containerMemoryLimit == "" {
		return 0, false
	}
	limit, err := strconv.ParseInt(containerMemoryLimit, 10, 64)
	if err != nil || limit <= 0 {
		return 0, false
	}
	return int64(float64(limit) * memoryLimitRatio), true
}
