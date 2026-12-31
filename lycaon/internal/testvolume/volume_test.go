//go:build darwin || linux

package testvolume

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestVolumeKeepsItsContentsAcrossEjectAndRemount(t *testing.T) {
	volume, ran := New(t, Movable)
	if ran {
		return
	}
	dir := volume.Dir(t, "project")
	path := filepath.Join(dir, "kept.txt")
	testutil.FailErr(t, "write", os.WriteFile(path, []byte("kept"), 0o600))
	volume.Eject(t)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("file visible while ejected: %v", err)
	}
	volume.Remount(t)
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read after remount", err)
	if string(raw) != "kept" {
		t.Fatalf("contents = %q", raw)
	}
	volume.MakeReadOnly(t)
	if err := os.WriteFile(filepath.Join(volume.Root, "new.txt"), nil, 0o600); err == nil {
		t.Fatal("wrote to a read-only volume")
	}
}

func sameDevice(t *testing.T, a, b string) bool {
	t.Helper()
	statOf := func(path string) *syscall.Stat_t {
		info, err := os.Stat(path)
		testutil.FailErr(t, "stat "+path, err)
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			t.Fatalf("stat %s returned %T, want *syscall.Stat_t", path, info.Sys())
		}
		return st
	}
	return statOf(a).Dev == statOf(b).Dev
}

func TestNoCloneVolumeIsASeparateFilesystem(t *testing.T) {
	volume, ran := New(t, NoClone)
	if ran {
		return
	}
	parentPath := filepath.Dir(volume.Root)
	siblingPath := filepath.Join(parentPath, "same-device-sibling")
	testutil.FailErr(t, "create sibling directory", os.Mkdir(siblingPath, 0o750))
	childPath := volume.Dir(t, "child")

	if !sameDevice(t, siblingPath, parentPath) {
		t.Fatalf("ordinary sibling %q does not share device with parent %q", siblingPath, parentPath)
	}
	if sameDevice(t, volume.Root, parentPath) || sameDevice(t, volume.Root, siblingPath) {
		t.Fatalf("volume root %q shares a filesystem device with its parent/sibling", volume.Root)
	}
	if !sameDevice(t, childPath, volume.Root) {
		t.Fatalf("volume child %q does not share device with mounted root %q", childPath, volume.Root)
	}
}

func TestSharedScopeNamesAreUniqueAndFilesystemSafe(t *testing.T) {
	first := sharedScopeName(t)
	second := sharedScopeName(t)
	if first == second {
		t.Fatalf("two scopes share a name: %s", first)
	}
	for _, name := range []string{first, second} {
		if !strings.HasPrefix(name, "t") {
			t.Fatalf("scope name lacks its counter: %s", name)
		}
		if strings.ContainsAny(name, "/: ") {
			t.Fatalf("scope name keeps unsafe characters: %s", name)
		}
	}
}
