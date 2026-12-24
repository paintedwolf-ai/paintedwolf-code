package backup_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The checkpoint of a finished round does not hold what a later round on the
// same branch has written since.
func TestBackupKeepsTheTreeOfEveryOpenRound(t *testing.T) {
	t.Parallel()
	for _, status := range []api.WorkerStatus{
		api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld,
		api.WorkerStatusFailed, api.WorkerStatusCanceled, api.WorkerStatusComplete,
	} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			fx := setupCheckpointBackupFixture(t)
			_, err := fx.database.ExecContext(t.Context(), `UPDATE worker_jobs SET status='complete' WHERE id='job-cp'`)
			testutil.FailErr(t, "finish the first round", err)
			_, err = fx.database.ExecContext(t.Context(),
				`INSERT INTO worker_jobs(id,project_id,agent_type,prompt,brief,workspace_relpath,status,created_at) VALUES('job-next',?,'implementer','work','work',?,?,'2026-01-02T00:00:00Z')`,
				testdbseed.DefaultProjectID, fx.branchRel, status)
			testutil.FailErr(t, "start the next round", err)
			work := filepath.Join(fx.root, filepath.FromSlash(fx.branchRel), "newest.go")
			testutil.FailErr(t, "create branch tree", os.MkdirAll(filepath.Dir(work), 0o700))
			testutil.FailErr(t, "write the next round's work", os.WriteFile(work, []byte("package newest\n"), 0o600))

			_, manifest, err := createArchive(t, t.Context(), backup.CreateOpts{
				ConfigDir: fx.root, DBPath: filepath.Join(fx.root, "store.db"), SQLDB: fx.database, AppVersion: "test", SchemaUserVersion: db.SchemaVersion,
			})
			testutil.FailErr(t, "create backup", err)
			held := slices.ContainsFunc(manifest.Files, func(file backup.FileEntry) bool { return file.RelPath == fx.branchRel+"/newest.go" })
			if want := status != api.WorkerStatusComplete; held != want {
				t.Fatalf("backup holds the newest work = %t, want %t", held, want)
			}
		})
	}
}
