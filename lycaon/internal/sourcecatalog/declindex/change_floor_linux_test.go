//go:build linux

package declindex

import (
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// changeClock reads the clock that stamps a change. A file can already carry a
// finer time from the same tick.
func changeClock(t *testing.T) int64 {
	t.Helper()
	var now unix.Timespec
	testutil.FailErr(t, "read coarse clock", unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &now))
	return now.Nano()
}

// Linux tells a reader that a writer or a writable mapping exists.
const mappedWritersVisible = true

// Both measured file systems, whatever the temporary directory is on.
var changeFloorTestDirs = []string{"", "/dev/shm"}
