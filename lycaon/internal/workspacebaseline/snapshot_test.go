package workspacebaseline_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

func TestCapturePropagatesUnexpectedJobLookupError(t *testing.T) {
	root := t.TempDir()
	sqlDB, err := db.Open(filepath.Join(root, "state.db"))
	testutil.FailErr(t, "open db", err)
	// Close DB before Capture so looking up worker_jobs fails with an unexpected DB error.
	testutil.FailErr(t, "close db", sqlDB.Close())

	branch := filepath.Join(root, "branch")
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(branch, "a.txt"), []byte("hello\n"), 0o644))

	store := workspacebaseline.New(sqlDB, sourceblob.New(filepath.Join(root, "blobs")), filepath.Join(root, "manifests"))
	roots := []projectroot.RootRef{{ID: "r1", Path: branch, IsPrimary: true}}
	if _, err := store.Capture(t.Context(), "job-1", workspacebaseline.Branch(roots, branch)); err == nil {
		t.Fatal("expected Capture to propagate unexpected worker_jobs lookup error, got nil")
	}
}
