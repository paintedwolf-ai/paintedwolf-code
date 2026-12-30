package fspath_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHeldDirectoryNames(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	testutil.FailErr(t, "root", err)
	defer func() { _ = root.Close() }()
	for _, name := range []string{".", "..", "a/b", "a/../b", "/a", "a\x00b"} {
		if child, err := fspath.OpenDirectory(root, name, nil); child != nil || !errors.Is(err, os.ErrInvalid) {
			t.Errorf("opened %q: %v", name, err)
		}
	}
	name := `a\b`
	if runtime.GOOS == "windows" {
		if child, err := fspath.OpenDirectory(root, name, nil); child != nil || !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("nested path: %v", err)
		}
		name = "child"
	}
	testutil.FailErr(t, "mkdir", root.Mkdir(name, 0755))
	info, err := root.Lstat(name)
	testutil.FailErr(t, "list", err)
	held, err := fspath.OpenDirectory(root, name, info)
	testutil.FailErr(t, "open", err)
	testutil.FailErr(t, "close", held.Close())
	testutil.FailErr(t, "move", root.Rename(name, "moved"))
	if other, err := fspath.OpenDirectory(root, name, info); other != nil || err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("disappeared after listing: %v", err)
	}
	testutil.FailErr(t, "replace", root.Mkdir(name, 0755))
	if other, err := fspath.OpenDirectory(root, name, info); other != nil || err == nil {
		t.Fatalf("replacement accepted: %v", err)
	}
	chain := fspath.ParentChain{Root: root}
	defer chain.Close()
	parent, err := chain.Parent(filepath.Join(name, "nested", "file"), true)
	testutil.FailErr(t, "build", err)
	heldInfo, err := parent.Stat(".")
	testutil.FailErr(t, "stat", err)
	onDisk, err := root.Stat(filepath.Join(name, "nested"))
	testutil.FailErr(t, "verify", err)
	if !os.SameFile(heldInfo, onDisk) {
		t.Fatal("wrong directory")
	}
}
