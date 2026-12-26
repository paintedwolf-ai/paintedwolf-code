//go:build darwin && cgo

package repochange

import (
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/unix"
)

// watchOpening is the instant before a watch's stream started. FSEvents can
// report an earlier change seconds into the watch. The resync that opens every
// watch already covers it, so such a report is not a new change.
type watchOpening struct {
	floor  fspath.ChangeFloor
	device uint64
	clock  unix.Timeval
}

func openingAt(root string) watchOpening {
	folder, err := os.OpenFile(root, fspath.DirectoryOpenFlags, 0)
	if err != nil {
		return watchOpening{}
	}
	defer func() { _ = folder.Close() }()
	clock, err := clockSetting()
	if err != nil {
		return watchOpening{}
	}
	floor := fspath.FolderChangeFloor(folder)
	info, err := folder.Stat()
	if err != nil {
		return watchOpening{}
	}
	return watchOpening{floor: floor, device: fspath.ObserveFile(info).Identity.Device, clock: clock}
}

// covers reports whether the entry at path is as it was at the opening. The
// floor holds for the root's volume, and only until the clock is set: a later
// change could then carry an earlier time. A missing entry may have been
// removed since.
func (o watchOpening) covers(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	seen := fspath.ObserveFile(info)
	if seen.Identity.Device != o.device || !o.floor.Settles(seen) {
		return false
	}
	clock, err := clockSetting()
	return err == nil && clock == o.clock
}

// clockSetting is wall time less the monotonic clock. Setting the clock, in
// either direction, is what changes it.
func clockSetting() (unix.Timeval, error) {
	setting, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return unix.Timeval{}, err
	}
	return *setting, nil
}
