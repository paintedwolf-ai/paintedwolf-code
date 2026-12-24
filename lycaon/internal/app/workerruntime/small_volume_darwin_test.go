package workerruntime

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func ranInOwnMountNamespace(*testing.T) bool { return false }

func mountSmallVolume(t *testing.T, path string) {
	t.Helper()
	testutil.MountDiskImage(t, path, "HFS+")
}
