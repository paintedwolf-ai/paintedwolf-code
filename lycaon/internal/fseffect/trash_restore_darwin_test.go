//go:build darwin

package fseffect

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A Trash entry that does not come back leaves no folder at its old place.
func TestAFailedTrashRestoreLeavesNoFolder(t *testing.T) {
	trash, root := t.TempDir(), t.TempDir()
	kept := filepath.Join(trash, "kept.txt")
	testutil.FailErr(t, "write a Trash entry", os.WriteFile(kept, []byte("text"), 0o600))
	identity, err := fspath.EntryIdentity(kept)
	testutil.FailErr(t, "identify the Trash entry", err)
	testutil.FailErr(t, "close the folder to writes", os.Chmod(trash, 0o500)) //nolint:gosec // The owner must keep reading it.
	t.Cleanup(func() { _ = os.Chmod(trash, 0o700) })                          //nolint:gosec // Restores the owner's access.
	for name, source := range map[string][2]string{
		"gone":      {filepath.Join(trash, "gone.txt"), identity},
		"exchanged": {kept, "1:2:3:4"},
		"held":      {kept, identity},
	} {
		if err := RestoreNativeTrash(source[0], Location{Root: root, Rel: filepath.FromSlash("new/deeper/file.txt")}, source[1]); err == nil {
			t.Fatalf("%s entry was restored", name)
		}
		entries, err := os.ReadDir(root)
		testutil.FailErr(t, "list the folder", err)
		if len(entries) != 0 {
			t.Fatalf("%s entry left %v behind", name, entries)
		}
	}
}
