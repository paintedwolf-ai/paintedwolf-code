package sourcesnapshot

import (
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// swapPaths exchanges two entries in one step.
func swapPaths(t *testing.T, left, right string) {
	t.Helper()
	testutil.FailErr(t, "swap", unix.RenamexNp(left, right, unix.RENAME_SWAP))
}
