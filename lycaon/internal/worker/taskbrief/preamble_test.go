package taskbrief

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestScopeAbsentOnDiskOnlyAcceptsNotExist(t *testing.T) {
	root := t.TempDir()
	if !scopeAbsentOnDisk(root, []string{"missing/file.go"}) {
		t.Fatal("confirmed missing path should report absent")
	}

	// Place a regular file at "blocked" so stat("blocked/child.go") fails with
	// ENOTDIR rather than ENOENT.
	blocker := filepath.Join(root, "blocked")
	testutil.FailErr(t, "write blocker file", os.WriteFile(blocker, []byte("x"), 0o600))
	if scopeAbsentOnDisk(root, []string{"blocked/child.go"}) {
		t.Fatal("non-ENOENT stat error was treated as absent on disk")
	}
}
