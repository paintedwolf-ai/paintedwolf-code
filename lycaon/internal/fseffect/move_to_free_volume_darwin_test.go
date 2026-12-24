package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/processfixture"
)

func TestMoveToFreeOnVolumesWithoutExclusiveRenames(t *testing.T) {
	for _, filesystem := range []string{"ExFAT", "MS-DOS"} {
		t.Run(filesystem, func(t *testing.T) {
			volume := filepath.Join(t.TempDir(), "volume")
			testutil.FailErr(t, "create mount point", os.Mkdir(volume, 0o700))
			processfixture.MountDiskImage(t, volume, filesystem)
			testutil.FailErr(t, "make folder", os.MkdirAll(filepath.Join(volume, "folder", "inside"), 0o700))
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(volume, "file"), []byte("saved"), 0o600))
			testutil.FailErr(t, "move folder", renameIdentifiedEntry(t, volume, "folder", "moved"))
			testutil.FailErr(t, "move file", MoveToFree(Location{Root: volume, Rel: "file"}, Location{Root: volume, Rel: "moved/file"}))
			if err := MoveToFree(Location{Root: volume, Rel: "moved/file"}, Location{Root: volume, Rel: "moved/inside"}); !errors.Is(err, os.ErrExist) {
				t.Fatalf("move to a taken name = %v", err)
			}
			if body, err := os.ReadFile(filepath.Join(volume, "moved", "file")); err != nil || string(body) != "saved" {
				t.Fatalf("moved file = %q, %v", body, err)
			}
			// The caller recorded this identity, and a copy cannot keep it.
			if err := renameIdentifiedEntry(t, volume, "moved/file", "elsewhere"); err == nil {
				t.Fatal("moved an identified file without its identity")
			}
		})
	}
}
