//go:build !windows

package backup

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/editoroutbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRestoreStaysRepeatableUntilItsEndIsDurable(t *testing.T) {
	t.Parallel()
	root, decision := stageDraftRestore(t, 3)
	restore, err := loadPendingRestore(root)
	testutil.FailErr(t, "load pending restore", err)
	testutil.FailErr(t, "prepare destinations", restore.prepareFileDestinations(root))
	testutil.FailErr(t, "install files", restore.installFiles(t.Context(), root))
	testutil.FailErr(t, "delete files", restore.deleteFiles(root))

	// The marker can be removed, but its directory cannot be opened for the sync.
	testutil.FailErr(t, "deny directory sync", os.Chmod(root, 0o300)) //nolint:gosec // A directory needs its search bit.
	err = restore.commit()
	testutil.FailErr(t, "allow directory sync", os.Chmod(root, 0o700)) //nolint:gosec // A directory needs its search bit.
	if os.Geteuid() != 0 && err == nil {
		t.Fatal("restore ended although the marker's removal may not be durable")
	}
	testutil.FailErr(t, "record the unfinished end", restore.recordFailure(fs.ErrPermission))
	testutil.FailErr(t, "repeat the restore", ApplyPending(t.Context(), root))
	requireRestored(t, root, decision)
}

func TestUnrecordedRestoreFailureIsReported(t *testing.T) {
	t.Parallel()
	root, decision := stageSmallRestore(t)
	last := len(decision.DeleteRelPaths) - 1
	stopRestoreAfter(t, root, len(decision.Files)+last, func(restore *pendingRestore) {
		testutil.FailErr(t, "checkpoint progress", restore.checkpointProgress())
	})
	blocked := filepath.Join(root, filepath.FromSlash(decision.DeleteRelPaths[last]))
	testutil.FailErr(t, "clear last deletion", os.Remove(blocked))
	testutil.FailErr(t, "block last deletion", os.MkdirAll(filepath.Join(blocked, "child"), 0o700))
	release, err := editoroutbox.Acquire(t.Context(), root)
	testutil.FailErr(t, "create editor lock", err)
	release()

	// Only the blocked deletion is left, and its folder is not the root, so
	// nothing but the marker needs the root to be writable.
	testutil.FailErr(t, "deny marker replacement", os.Chmod(root, 0o500)) //nolint:gosec // A directory needs its search bit.
	t.Cleanup(func() { _ = os.Chmod(root, 0o700) })                       //nolint:gosec // A directory needs its search bit.
	err = ApplyPending(t.Context(), root)
	if err == nil {
		t.Fatal("restore completed although a deletion is blocked")
	}
	if os.Geteuid() != 0 && (!errors.Is(err, syscall.ENOTEMPTY) || !errors.Is(err, fs.ErrPermission)) {
		t.Fatalf("restore error = %v, want the blocked deletion and the marker that could not be written", err)
	}
}
