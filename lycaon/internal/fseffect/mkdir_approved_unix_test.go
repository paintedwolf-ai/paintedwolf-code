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
	id, undo, err := MkdirApproved(loc, parent, 0o700)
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
	if _, _, err := CreateApprovedFile(loc, "", 0o600); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("create without parent review = %v, want invalid path", err)
	}
	entry, undo, err := CreateApprovedFile(loc, parent, 0o600)
	testutil.FailErr(t, "create approved file", err)
	path := filepath.Join(root, loc.Rel)
	testutil.FailErr(t, "save file content", os.WriteFile(path, []byte("reviewed"), 0o600))
	if _, _, err := CreateApprovedFile(loc, parent, 0o600); !errors.Is(err, os.ErrExist) {
		t.Fatalf("repeat create = %v, want existing file error", err)
	}
	// Undo must keep a file that was modified after creation.
	undo()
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

func TestApprovedFileModeFollowsUmaskAndUndoRemovesUnchanged(t *testing.T) {
	root := t.TempDir()
	parent := approvedTestIdentity(t, root)

	// Measure the process umask by creating a probe file with 0666.
	probe := filepath.Join(root, "umask-probe")
	f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	testutil.FailErr(t, "create umask probe", err)
	testutil.FailErr(t, "close umask probe", f.Close())
	probeInfo, err := os.Lstat(probe)
	testutil.FailErr(t, "stat umask probe", err)
	wantOrdinaryPerm := probeInfo.Mode().Perm()

	ordLoc := Location{Root: root, Rel: "ordinary.txt"}
	_, undoOrd, err := CreateApprovedFile(ordLoc, parent, 0o666)
	testutil.FailErr(t, "create ordinary approved file", err)
	ordInfo, err := os.Lstat(filepath.Join(root, ordLoc.Rel))
	testutil.FailErr(t, "stat ordinary approved file", err)
	if ordInfo.Mode().Perm() != wantOrdinaryPerm {
		t.Fatalf("ordinary file mode = %o, want %o (0666 less umask)", ordInfo.Mode().Perm(), wantOrdinaryPerm)
	}
	undoOrd()
	if _, err := os.Lstat(filepath.Join(root, ordLoc.Rel)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unchanged file still exists after undo: %v", err)
	}

	secLoc := Location{Root: root, Rel: "secret.key"}
	_, undoSec, err := CreateApprovedFile(secLoc, parent, 0o600)
	testutil.FailErr(t, "create secret approved file", err)
	secInfo, err := os.Lstat(filepath.Join(root, secLoc.Rel))
	testutil.FailErr(t, "stat secret approved file", err)
	if secInfo.Mode().Perm() != 0o600 {
		t.Fatalf("secret file mode = %o, want 0600", secInfo.Mode().Perm())
	}
	undoSec()
	if _, err := os.Lstat(filepath.Join(root, secLoc.Rel)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unchanged secret file still exists after undo: %v", err)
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
