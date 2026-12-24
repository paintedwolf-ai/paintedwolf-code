package workerruntime

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/processfixture"
)

func ranInOwnMountNamespace(*testing.T) bool { return false }

func mountSmallVolume(t *testing.T, path string) {
	t.Helper()
	processfixture.MountDiskImage(t, path, "HFS+")
}
