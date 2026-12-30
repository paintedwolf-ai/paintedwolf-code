package fseffect_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
)

// Memory cards and USB sticks often use filesystems that have neither exclusive
// renames nor hard links on macOS.
func TestCreateOnlyOnVolumesWithoutExclusiveRenames(t *testing.T) {
	for _, filesystem := range []string{"ExFAT", "MS-DOS"} {
		t.Run(filesystem, func(t *testing.T) {
			volume := filepath.Join(t.TempDir(), "volume")
			testutil.FailErr(t, "create mount point", os.Mkdir(volume, 0o700))
			testvolume.MountDiskImage(t, volume, filesystem)
			fseffect.ExerciseCreateOnlyVolume(t, volume)
		})
	}
}
