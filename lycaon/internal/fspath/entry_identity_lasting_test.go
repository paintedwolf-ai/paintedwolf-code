//go:build darwin || linux

package fspath

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A folder put in the place of another is never taken for it, even with the same
// inode number. Where the filesystem marks each entry, a folder stays itself
// while its contents change.
func TestLastingIdentityNeverTakesOneEntryForAnother(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "folder")
	testutil.FailErr(t, "make the folder", os.Mkdir(path, 0o755))
	seen := func() (string, FileObservation) {
		identity, err := LastingIdentity(path)
		testutil.FailErr(t, "identify the folder", err)
		info, err := os.Lstat(path)
		testutil.FailErr(t, "look at the folder", err)
		return identity, ObserveFile(info)
	}
	before, first := seen()
	testutil.FailErr(t, "fill the folder", os.WriteFile(filepath.Join(path, "file"), nil, 0o600))
	filled, later := seen()
	if filled != before {
		t.Fatalf("a folder became another by its contents: %q, then %q", before, filled)
	}
	later.Changed = first.Changed + 1
	inode := fmt.Sprintf("%d:%d", first.Identity.Device, first.Identity.Inode)
	for _, unmarked := range []string{inode, inode + ":0:0"} {
		if lastingIdentity(unmarked, first) != lastingIdentity(unmarked, first) || lastingIdentity(unmarked, first) == lastingIdentity(unmarked, later) {
			t.Errorf("%q does not tell a later entry from the first", unmarked)
		}
	}
	testutil.FailErr(t, "replace the folder", os.Rename(path, path+".before"))
	testutil.FailErr(t, "make another", os.Mkdir(path, 0o755))
	if other, _ := seen(); other == before {
		t.Fatalf("another folder has the identity %q", before)
	}
}
