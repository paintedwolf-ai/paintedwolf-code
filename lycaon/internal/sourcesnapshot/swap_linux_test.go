package sourcesnapshot

import (
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// swapPaths exchanges two entries in one step.
func swapPaths(t *testing.T, left, right string) {
	t.Helper()
	testutil.FailErr(t, "swap", unix.Renameat2(unix.AT_FDCWD, left, unix.AT_FDCWD, right, unix.RENAME_EXCHANGE))
}
