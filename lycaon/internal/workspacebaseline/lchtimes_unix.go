//go:build darwin || linux

package workspacebaseline

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// lchtimes sets a symlink's own modification time without following it.
func lchtimes(parent *os.Root, path string, stamp time.Time) error {
	dir, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	ts := unix.NsecToTimespec(stamp.UnixNano())
	return unix.UtimesNanoAt(int(dir.Fd()), path, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
}
