package workspacebaseline_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

func TestCapturePropagatesUnexpectedJobLookupError(t *testing.T) {
	root := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(root, "state.db"))
	// Fail only the worker_jobs lookup while keeping the database open so
	// subsequent store operations without a job lookup still succeed.
	_, err := sqlDB.ExecContext(t.Context(), `DROP TABLE worker_jobs`)
	testutil.FailErr(t, "drop worker_jobs", err)

	branch := filepath.Join(root, "branch")
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(branch, "a.txt"), []byte("hello\n"), 0o644))

	store := workspacebaseline.New(sqlDB, sourceblob.New(filepath.Join(root, "blobs")), filepath.Join(root, "manifests"))
	roots := []projectroot.RootRef{{ID: "r1", Path: branch, IsPrimary: true}}
	if _, err := store.Capture(t.Context(), "job-1", workspacebaseline.Branch(roots, branch)); err == nil {
		t.Fatal("expected Capture to propagate unexpected worker_jobs lookup error, got nil")
	}
	// Control: the store itself still works when no worker_jobs lookup is needed.
	manifest, err := store.Capture(t.Context(), "", workspacebaseline.Branch(roots, branch))
	testutil.FailErr(t, "capture without job lookup", err)
	if manifest == "" {
		t.Fatal("expected manifest path when capture succeeds without job lookup")
	}
}
