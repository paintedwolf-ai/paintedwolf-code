package repochangetest

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Settle waits until everything under root changed before the platform's
// current clock tick, so that a pass over it is not repeated for being recent.
func Settle(t testing.TB, root string) {
	t.Helper()
	testutil.WaitFor(t, "the clock passes the fixture's last change", func() bool {
		settled, tree := true, fspath.TakeTreeFloor(root)
		testutil.FailErr(t, "read fixture", filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.IsDir() && !entry.Type().IsRegular() {
				return err
			}
			file, err := os.Open(path) //nolint:gosec // The test made the folder it reads.
			if err != nil {
				return err
			}
			defer func() { _ = file.Close() }()
			floor := fspath.FileChangeFloor(file)
			if entry.IsDir() {
				floor = fspath.FolderChangeFloor(file)
			}
			info, err := file.Stat()
			if err != nil {
				return err
			}
			seen := fspath.ObserveFile(info)
			settled = settled && floor.Settles(seen) && tree.Settles(seen)
			return nil
		}))
		return settled
	})
}
