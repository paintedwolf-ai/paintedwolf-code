//go:build !windows

package repochange

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestReferenceStateComesFromOrdinaryFilesOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "HEAD")
	testutil.FailErr(t, "write HEAD", os.WriteFile(path, []byte("ref: refs/heads/main\n"), 0o600))
	gittest.RequireOrdinaryFile(t, path, 0, func() string {
		if _, err := readRefFile(path); err == nil {
			return "present"
		}
		return ""
	})
}

func TestWatchDirectoryRejectsAReplacedRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "watched")
	testutil.FailErr(t, "create watch root", os.Mkdir(root, 0o700))
	original, err := openWatchDirectory(root)
	testutil.FailErr(t, "open watch root", err)
	defer func() { _ = original.Close() }()
	testutil.FailErr(t, "move watch root", os.Rename(root, root+".old"))
	testutil.FailErr(t, "replace root with pipe", syscall.Mkfifo(root, 0o600))
	// Keep both ends open so an ordinary open would succeed without blocking.
	pipe, err := os.OpenFile(root, os.O_RDWR|syscall.O_NONBLOCK, 0)
	testutil.FailErr(t, "hold replacement pipe", err)
	defer func() { _ = pipe.Close() }()
	if f, err := openWatchDirectory(root); err == nil {
		_ = f.Close()
		t.Fatal("watch followed replacement pipe")
	}
	if mount := watchMountPoint(root); mount != "" {
		t.Fatalf("pipe gave a mount point %q", mount)
	}
}
