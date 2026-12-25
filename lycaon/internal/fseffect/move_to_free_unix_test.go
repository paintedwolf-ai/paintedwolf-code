//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMoveByCopyTakesOnlyAFreeName(t *testing.T) {
	root := t.TempDir()
	dir, err := os.Open(root)
	testutil.FailErr(t, "open folder", err)
	defer func() { _ = dir.Close() }()
	entry := func(name string) *openedParent { return &openedParent{fd: int(dir.Fd()), name: name} }
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, "a"), []byte("saved"), 0o640))
	attribute := unix.Setxattr(filepath.Join(root, "a"), "user.note", []byte("kept"), 0) == nil
	testutil.FailErr(t, "move to a free name", moveByCopy(entry("a"), entry("b")))
	info, err := os.Stat(filepath.Join(root, "b"))
	testutil.FailErr(t, "inspect moved file", err)
	if _, err := os.Lstat(filepath.Join(root, "a")); !os.IsNotExist(err) || info.Mode().Perm() != 0o640 {
		t.Fatalf("moved with mode %v, original %v", info.Mode(), err)
	}
	value := make([]byte, 8)
	if n, err := unix.Getxattr(filepath.Join(root, "b"), "user.note", value); attribute && (err != nil || string(value[:n]) != "kept") {
		t.Fatalf("attribute = %q, %v", value[:max(n, 0)], err)
	}
	testutil.FailErr(t, "write other file", os.WriteFile(filepath.Join(root, "taken"), []byte("theirs"), 0o600))
	if err := moveByCopy(entry("b"), entry("taken")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("move to a taken name = %v", err)
	}
	for name, want := range map[string]string{"b": "saved", "taken": "theirs"} {
		if body, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(body) != want {
			t.Fatalf("%s = %q, %v", name, body, err)
		}
	}
}

func TestMoveOverNewFolderKeepsAnOccupantAndLeavesNoFolder(t *testing.T) {
	root := t.TempDir()
	dir, err := os.Open(root)
	testutil.FailErr(t, "open folder", err)
	defer func() { _ = dir.Close() }()
	entry := func(name string) *openedParent { return &openedParent{fd: int(dir.Fd()), name: name} }
	testutil.FailErr(t, "make folder", os.MkdirAll(filepath.Join(root, "a", "inside"), 0o700))
	testutil.FailErr(t, "move to a free name", moveOverNewFolder(entry("a"), entry("b")))
	testutil.FailErr(t, "make an empty occupant", os.Mkdir(filepath.Join(root, "taken"), 0o700))
	if err := moveOverNewFolder(entry("b"), entry("taken")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("move to a taken name = %v", err)
	}
	if err := moveOverNewFolder(entry("missing"), entry("c")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("move a missing folder = %v", err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 2 {
		t.Fatalf("root holds %v, %v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(root, "b", "inside")); err != nil {
		t.Fatalf("moved folder: %v", err)
	}
}
