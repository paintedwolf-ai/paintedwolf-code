package workerruntime

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testvolume"
)

func ranInOwnMountNamespace(*testing.T) bool { return false }

func mountSmallVolume(t *testing.T, path string) {
	t.Helper()
	testvolume.MountDiskImage(t, path, "HFS+")
}
