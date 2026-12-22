//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestMkdirApprovedTraversesExecuteOnlyAncestor verifies that an execute-only
// (0111) ancestor directory (such as macOS /private/var/folders/... segments)
// does not cause MkdirApproved to fail with EACCES when the parent directory
// itself is accessible, while a substituted symlink is still refused.
func TestMkdirApprovedTraversesExecuteOnlyAncestor(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve temp dir", err)
	ancestor := filepath.Join(base, "exec-only-ancestor")
	parent := filepath.Join(ancestor, "TemporaryItems")
	testutil.FailErr(t, "mkdir parent", os.MkdirAll(parent, 0o700))

	// Make ancestor execute-only (searchable, not readable) before MkdirApproved.
	testutil.FailErr(t, "chmod ancestor 0111", os.Chmod(ancestor, 0o111))
	t.Cleanup(func() { _ = os.Chmod(ancestor, 0o700) })

	parentID, err := fspath.EntryIdentity(parent)
	testutil.FailErr(t, "identify parent", err)

	identity, undo, err := MkdirApproved(Location{Root: parent, Rel: "xcode-leaf"}, parentID)
	testutil.FailErr(t, "MkdirApproved under execute-only ancestor", err)
	if identity == "" || undo == nil {
		t.Fatalf("expected non-empty identity and undo, got identity=%q undo=%v", identity, undo != nil)
	}

	leaf := filepath.Join(parent, "xcode-leaf")
	info, err := os.Lstat(leaf)
	testutil.FailErr(t, "stat created leaf", err)
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("created leaf mode = %v, want 0700 dir", info.Mode())
	}

	undo()
	if _, err := os.Lstat(leaf); !os.IsNotExist(err) {
		t.Fatalf("undo left leaf behind: %v", err)
	}

	// Substitute parent with a symlink to a decoy directory; MkdirApproved must refuse.
	decoy := filepath.Join(base, "decoy")
	testutil.FailErr(t, "mkdir decoy", os.Mkdir(decoy, 0o700))
	testutil.FailErr(t, "restore ancestor mode for swap", os.Chmod(ancestor, 0o700))
	testutil.FailErr(t, "remove parent", os.Remove(parent))
	testutil.FailErr(t, "symlink parent to decoy", os.Symlink(decoy, parent))
	testutil.FailErr(t, "re-apply ancestor 0111", os.Chmod(ancestor, 0o111))

	if _, _, err := MkdirApproved(Location{Root: parent, Rel: "escaped"}, parentID); !errors.Is(err, ErrSymlink) && !errors.Is(err, ErrPostcondition) {
		t.Fatalf("substituted symlink err = %v, want ErrSymlink or ErrPostcondition", err)
	}
	if _, err := os.Lstat(filepath.Join(decoy, "escaped")); !os.IsNotExist(err) {
		t.Fatalf("decoy was modified through substituted symlink: %v", err)
	}
}
