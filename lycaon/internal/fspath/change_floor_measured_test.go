//go:build linux || darwin

package fspath

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Only the table of measured file systems may allow a floor: an entry that has
// one loses it when the table is empty.
func TestChangeFloorNeedsAMeasuredFileSystem(t *testing.T) {
	parent := t.TempDir()
	if runtime.GOOS == "linux" {
		var err error
		parent, err = os.MkdirTemp("/dev/shm", "change-floor") //nolint:usetesting // Needs a file system from the table.
		testutil.FailErr(t, "create folder", err)
		t.Cleanup(func() { testutil.FailErr(t, "remove folder", os.RemoveAll(parent)) })
	}
	path := filepath.Join(parent, "file")
	testutil.FailErr(t, "write", os.WriteFile(path, nil, 0o600))
	file, err := os.Open(path)
	testutil.FailErr(t, "open file", err)
	folder, err := os.Open(filepath.Dir(path))
	testutil.FailErr(t, "open folder", err)
	t.Cleanup(func() { testutil.FailErr(t, "close", errors.Join(file.Close(), folder.Close())) })

	old := FileObservation{Known: true, Changed: time.Unix(1_700_000_000, 1).UnixNano()}
	settles := func() [2]bool {
		return [2]bool{FileChangeFloor(file).Settles(old), FolderChangeFloor(folder).Settles(old)}
	}
	if got := settles(); got != [2]bool{true, true} {
		t.Fatalf("file and folder settle = %v on a measured file system", got)
	}
	measured := measuredFileSystems
	t.Cleanup(func() { measuredFileSystems = measured })
	measuredFileSystems = nil
	if got := settles(); got != [2]bool{} {
		t.Fatalf("file and folder settle = %v on a file system that was not measured", got)
	}
}
