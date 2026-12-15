//go:build darwin || linux

package sourcesnapshot

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDeltaProbeStaleChildAfterFIFOReplacementDoesNotBlock(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	writeSource(t, root, "keep.go", "package keep\n")
	writeSource(t, root, "a/child.go", "package a\n")
	scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 5, SubtreeEntries: 100, WalkEntries: 100})
	first := publishInitialSnapshot(t, store, root, scope)
	if first.FileCount != 2 {
		t.Fatalf("initial files = %d, want 2", first.FileCount)
	}

	testutil.FailErr(t, "remove a", os.RemoveAll(filepath.Join(root, "a")))
	testutil.FailErr(t, "mkfifo a", syscall.Mkfifo(filepath.Join(root, "a"), 0o600))

	second := publishControlledDelta(t, store, root, scope, first, "a/child.go")
	if second.FileCount != 1 {
		t.Fatalf("after FIFO replacement files = %d, want 1 (only keep.go)", second.FileCount)
	}
	assertSnapshotMatchesDirect(t, store, second, root, scope)
}
