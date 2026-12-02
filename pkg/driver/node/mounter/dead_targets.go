package mounter

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// deadTargets remembers which dead targets Mount has already reported to kubelet with an error, so
// each dead target produces one FailedMount event rather than one per republish. kubelet keeps one
// retry backoff per volume on the node, shared by every pod using it, so an error on every republish
// would keep doubling that backoff and delay healthy pods publishing the same volume. Each dead pod
// still adds one failure; when several dead pods of one volume first retry back to back, their
// failures compound that shared backoff until the next success. The event is best effort: kubelet
// rate-limits a pod's events and may drop it. The Warning Mount logs on each
// later republish is the reliable record.
//
// It holds one target path per dead pod volume on this node. An entry is removed when Unmount
// (NodeUnpublishVolume) has unmounted the target, when Mount finds the target no longer dead, and by
// the periodic cleanup once the target's <pv> directory is gone, so it cannot outgrow the pods on the
// node. A failed unmount keeps the entry, as the dead mount is still there. It is in memory only:
// after a CSI node restart each dead target is reported once more.
//
// It is a sync.Map, so Mount and Unmount never wait on each other or on the periodic cleanup. The
// zero value is ready to use.
type deadTargets struct {
	targets sync.Map // target path -> struct{}

	// stat is os.Stat; tests replace it.
	stat func(string) (os.FileInfo, error)
}

// firstReport records target and reports whether it was not recorded before.
func (d *deadTargets) firstReport(target string) bool {
	_, loaded := d.targets.LoadOrStore(target, struct{}{})
	return !loaded
}

// forget removes target, if recorded.
func (d *deadTargets) forget(target string) {
	d.targets.Delete(target)
}

// pruneMissing removes targets whose <pv> directory (the target's parent, which kubelet removes
// right after the target) no longer exists. It stats the parent, not the target: the target is a FUSE
// mount, and a stat on it could block the periodic cleanup.
func (d *deadTargets) pruneMissing() {
	stat := d.stat
	if stat == nil {
		stat = os.Stat
	}
	d.targets.Range(func(key, _ any) bool {
		target := key.(string)
		if _, err := stat(filepath.Dir(target)); errors.Is(err, fs.ErrNotExist) {
			d.targets.Delete(target)
		}
		return true
	})
}

// len returns the number of recorded targets.
func (d *deadTargets) len() int {
	n := 0
	d.targets.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}
