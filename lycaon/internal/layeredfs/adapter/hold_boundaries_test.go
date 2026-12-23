//go:build unix

package adapter

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSuggestSubrootsBoundary(t *testing.T) {
	outside := t.TempDir()
	src := t.TempDir()
	for _, sub := range []string{"pkg", "cmd", ".git", ".hidden"} {
		testutil.FailErr(t, "mkdir "+sub, os.MkdirAll(filepath.Join(src, sub), 0o755))
	}
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(src, "README.md"), []byte("hi"), 0o644))
	testutil.FailErr(t, "symlink dir", os.Symlink(outside, filepath.Join(src, "ext-link")))

	got := suggestSubroots([]RootGrant{
		{RootID: "primary", SourcePath: src},
		{RootID: "missing", SourcePath: filepath.Join(t.TempDir(), "absent")},
	})
	want := []string{"primary:cmd", "primary:pkg"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("suggestSubroots = %v, want %v (must skip .git, hidden dirs, files, symlinks, missing grants)", got, want)
	}
}

func TestMountBoundaryPresent(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "child")
	testutil.FailErr(t, "mkdir child", os.MkdirAll(sub, 0o755))

	// Positive: same-volume directory has no mount boundary.
	present, err := MountBoundaryPresent(sub)
	testutil.FailErr(t, "MountBoundaryPresent same volume", err)
	if present {
		t.Fatal("same-volume child reported mount boundary present")
	}

	// Negative: absent path and regular file report false (not a mount point).
	present, err = MountBoundaryPresent(filepath.Join(dir, "absent"))
	testutil.FailErr(t, "MountBoundaryPresent absent", err)
	if present {
		t.Fatal("absent path reported mount boundary present")
	}
	reg := filepath.Join(dir, "file.txt")
	testutil.FailErr(t, "write file", os.WriteFile(reg, []byte("x"), 0o644))
	present, err = MountBoundaryPresent(reg)
	testutil.FailErr(t, "MountBoundaryPresent regular file", err)
	if present {
		t.Fatal("regular file reported mount boundary present")
	}
}
