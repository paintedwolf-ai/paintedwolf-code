//go:build darwin || linux

package fseffect

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestApprovedDirectoryCanUndoOnlyItsOwnEmptyDirectory(t *testing.T) {
	root := t.TempDir()
	parent := approvedTestIdentity(t, root)
	loc := Location{Root: root, Rel: "new"}
	id, undo, err := MkdirApproved(loc, parent)
	testutil.FailErr(t, "create approved directory", err)
	path := filepath.Join(root, loc.Rel)
	if got := approvedTestIdentity(t, path); got != id {
		t.Fatalf("created directory identity = %q, want %q", got, id)
	}
	entry := filepath.Join(path, "keep")
	testutil.FailErr(t, "write into approved directory", os.WriteFile(entry, []byte("keep"), 0o600))
	undo()
	raw, err := os.ReadFile(entry)
	testutil.FailErr(t, "read file after undo attempt", err)
	if string(raw) != "keep" {
		t.Fatalf("undo changed directory contents: %q", raw)
	}
	testutil.FailErr(t, "remove test entry", os.Remove(entry))
	undo()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat after undo = %v, want missing directory", err)
	}
}

func TestApprovedFileOpensOnlyTheReviewedEntryAndDoesNotReplaceIt(t *testing.T) {
	root := t.TempDir()
	parent := approvedTestIdentity(t, root)
	loc := Location{Root: root, Rel: "reviewed"}
	if _, err := CreateApprovedFile(loc, ""); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("create without parent review = %v, want invalid path", err)
	}
	entry, err := CreateApprovedFile(loc, parent)
	testutil.FailErr(t, "create approved file", err)
	path := filepath.Join(root, loc.Rel)
	testutil.FailErr(t, "save file content", os.WriteFile(path, []byte("reviewed"), 0o600))
	if _, err := CreateApprovedFile(loc, parent); !errors.Is(err, os.ErrExist) {
		t.Fatalf("repeat create = %v, want existing file error", err)
	}

	file, err := OpenApprovedFileRead(loc, parent, entry)
	testutil.FailErr(t, "open reviewed file", err)
	raw, readErr := io.ReadAll(file)
	testutil.FailErr(t, "close reviewed file", file.Close())
	testutil.FailErr(t, "read reviewed file", readErr)
	if string(raw) != "reviewed" {
		t.Fatalf("reviewed bytes = %q, want original contents", raw)
	}
	other := filepath.Join(root, "other")
	testutil.FailErr(t, "create unrelated entry", os.WriteFile(other, []byte("other"), 0o600))
	if file, err := OpenApprovedFileRead(loc, parent, approvedTestIdentity(t, other)); !errors.Is(err, ErrPredicateChanged) {
		if file != nil {
			_ = file.Close()
		}
		t.Fatalf("open with unrelated entry identity = %v, want changed predicate", err)
	}
}

func approvedTestIdentity(t *testing.T, path string) string {
	t.Helper()
	file, err := os.Open(path)
	testutil.FailErr(t, "open fixture identity", err)
	defer func() { testutil.FailErr(t, "close fixture identity", file.Close()) }()
	id, err := fspath.FileIdentity(file)
	testutil.FailErr(t, "read fixture identity", err)
	return id
}
