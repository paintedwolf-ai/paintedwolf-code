//go:build linux

package declindex

import (
	"time"

	"golang.org/x/sys/unix"
)

// kernelClockNow returns this kernel's coarse realtime clock, which bounds
// inode mtime/ctime stamping on local Linux filesystems without guessing a
// fixed tick duration. If CLOCK_REALTIME_COARSE is unavailable, it reports
// ok=false instead of substituting finer time.Now(), which could exceed an
// inode timestamp within the same coarse tick.
func kernelClockNow() (time.Time, bool) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &ts); err == nil {
		return time.Unix(ts.Sec, ts.Nsec), true
	}
	return time.Time{}, false
}
