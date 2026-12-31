package workspacebaseline_test

import (
	"os"
	"path/filepath"
	"strings"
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
	_, err := sqlDB.ExecContext(t.Context(), `DROP TABLE worker_jobs`)
	testutil.FailErr(t, "drop worker_jobs", err)

	branch := filepath.Join(root, "branch")
	testutil.FailErr(t, "mkdir branch", os.MkdirAll(branch, 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(branch, "a.txt"), []byte("hello\n"), 0o644))

	store := workspacebaseline.New(sqlDB, sourceblob.New(filepath.Join(root, "blobs")), filepath.Join(root, "manifests"))
	roots := []projectroot.RootRef{{ID: "r1", Path: branch, IsPrimary: true}}
	// Recording the baseline would fail too, so only the lookup's own error proves it was not swallowed.
	_, err = store.Capture(t.Context(), "job-1", workspacebaseline.Branch(roots, branch))
	if err == nil || !strings.Contains(err.Error(), "lookup worker job job-1 project") {
		t.Fatalf("Capture error = %v, want the worker job lookup's error", err)
	}
}
