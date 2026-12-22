//go:build linux

package declindex

import (
	"time"

	"golang.org/x/sys/unix"
)

// kernelClockNow returns this kernel's coarse realtime clock, which bounds
// inode mtime/ctime stamping on local Linux filesystems without guessing a
// fixed tick duration.
func kernelClockNow() time.Time {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &ts); err == nil {
		return time.Unix(ts.Sec, ts.Nsec)
	}
	return time.Now()
}
