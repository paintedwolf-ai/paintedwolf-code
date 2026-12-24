//go:build linux || darwin

package fspath

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Only the table of measured file systems may allow a floor: a file that has
// one loses it when the table is empty.
func TestChangeFloorNeedsAMeasuredFileSystem(t *testing.T) {
	parent := t.TempDir()
	if runtime.GOOS == "linux" {
		var err error
		parent, err = os.MkdirTemp("/dev/shm", "change-floor")
		testutil.FailErr(t, "create folder", err)
		t.Cleanup(func() { testutil.FailErr(t, "remove folder", os.RemoveAll(parent)) })
	}
	path := filepath.Join(parent, "file")
	testutil.FailErr(t, "write", os.WriteFile(path, nil, 0o600))
	file, err := os.Open(path)
	testutil.FailErr(t, "open file", err)
	t.Cleanup(func() { testutil.FailErr(t, "close", file.Close()) })

	old := FileObservation{Known: true, Changed: time.Unix(1_700_000_000, 1).UnixNano()}
	if !FileChangeFloor(file).Settles(old) {
		t.Fatal("an old file does not settle on a measured file system")
	}
	measured := measuredFileSystems
	t.Cleanup(func() { measuredFileSystems = measured })
	measuredFileSystems = nil
	if FileChangeFloor(file).Settles(old) {
		t.Fatal("a file settles on a file system that was not measured")
	}
}
