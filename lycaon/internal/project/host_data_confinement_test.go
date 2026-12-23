package project

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHostDataDirAndSubdirEnforceSingleComponentAndHeldRoot(t *testing.T) {
	dataDir := t.TempDir()

	// Positive: normal UUID and path-derived IDs.
	for _, id := range []string{"proj-123", "path-0123456789abcdef"} {
		dir, err := EnsureHostDataDir(dataDir, id)
		testutil.FailErr(t, "EnsureHostDataDir "+id, err)
		info, err := os.Stat(dir)
		testutil.FailErr(t, "stat host data dir", err)
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
			t.Fatalf("dir perm = %o, want 0700", info.Mode().Perm())
		}
		sub, err := HostSubdir(dataDir, id, "cache/scans")
		testutil.FailErr(t, "HostSubdir "+id, err)
		subInfo, err := os.Stat(sub)
		testutil.FailErr(t, "stat host subdir", err)
		if runtime.GOOS != "windows" && subInfo.Mode().Perm() != 0o700 {
			t.Fatalf("subdir perm = %o, want 0700", subInfo.Mode().Perm())
		}
	}

	// Negative: invalid project IDs.
	for _, badID := range []string{"", ".", "..", "../escape", "a/b", `a\b`} {
		if got := HostDataDir(dataDir, badID); got != "" {
			t.Fatalf("HostDataDir(%q) = %q, want empty", badID, got)
		}
		if _, err := EnsureHostDataDir(dataDir, badID); err == nil {
			t.Fatalf("EnsureHostDataDir(%q) succeeded, want error", badID)
		}
	}

	// Negative: absolute or escaping subdir, and symlink escape inside project host root.
	for _, badRel := range []string{"", ".", "/etc", "../escape"} {
		if _, err := HostSubdir(dataDir, "proj-123", badRel); err == nil {
			t.Fatalf("HostSubdir(%q) succeeded, want error", badRel)
		}
	}

	outside := t.TempDir()
	projRoot, err := EnsureHostDataDir(dataDir, "proj-link")
	testutil.FailErr(t, "EnsureHostDataDir proj-link", err)
	testutil.FailErr(t, "symlink escape", os.Symlink(outside, filepath.Join(projRoot, "link")))
	if _, err := HostSubdir(dataDir, "proj-link", "link/sub"); err == nil {
		t.Fatal("HostSubdir traversed symlink outside project host root")
	}
	if _, err := os.Stat(filepath.Join(outside, "sub")); !os.IsNotExist(err) {
		t.Fatalf("outside directory was created: %v", err)
	}
}
