package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// A comparison that cannot be read does not say that a round changed nothing, however the round ends:
// its changes stay in its workspace or go to the recovery folder.
func TestARoundsChangesSurviveAComparisonThatCannotBeRead(t *testing.T) {
	const edit = "unpromoted edit\n"
	ends := map[string]func(*testing.T, *worker.SQLQueue, *api.WorkerTask) error{
		"finished": func(t *testing.T, q *worker.SQLQueue, claimed *api.WorkerTask) error {
			_, err := q.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete", Summary: "done"})
			return err
		},
		"failed": func(t *testing.T, q *worker.SQLQueue, claimed *api.WorkerTask) error {
			_, err := q.Fail(t.Context(), claimed, errors.New("provider failed"))
			return err
		},
		"stopped": func(t *testing.T, q *worker.SQLQueue, claimed *api.WorkerTask) error {
			return q.Cancel(t.Context(), claimed.ID, nil)
		},
	}
	unreadable := map[string]func(*testing.T, *engineFixture, *api.WorkerTask) (restore func()){
		"changed file": func(t *testing.T, _ *engineFixture, task *api.WorkerTask) func() {
			path := filepath.Join(task.WorkspaceRoot, "app.txt")
			testutil.FailErr(t, "close the file", os.Chmod(path, 0))
			return func() {}
		},
		"workspace after a restart": func(t *testing.T, f *engineFixture, task *api.WorkerTask) func() {
			f.boot()
			parent := filepath.Dir(task.WorkspaceRoot)
			testutil.FailErr(t, "close the folder", os.Chmod(parent, 0))
			reopen := func() { testutil.FailErr(t, "open the folder", os.Chmod(parent, 0o700)) }
			t.Cleanup(reopen)
			return reopen
		},
	}
	for read, breakRead := range unreadable {
		for name, end := range ends {
			t.Run(read+"/"+name, func(t *testing.T) {
				f := newEngineFixture(t)
				task := f.claimMaterializedWorker()
				testutil.FailErr(t, "read claim", f.database.QueryRowContext(t.Context(), `SELECT claim_token FROM worker_jobs WHERE id = ?`, task.ID).Scan(&task.ClaimToken))
				writeTreeFile(t, task.WorkspaceRoot, "app.txt", edit)

				restore := breakRead(t, f, task)
				endErr := end(t, f.engine.Queue, task)
				restore()

				got, _ := f.engine.Queue.Get(task.ID)
				kept := filepath.Join(task.WorkspaceRoot, "app.txt")
				if _, err := os.Lstat(kept); errors.Is(err, os.ErrNotExist) {
					record := onlyRecord(t, f.engine, task.ID)
					kept = filepath.Join(record.QuarantineDir, "changed", fixtureRootID, "app.txt")
				} else if got.Status.IsTerminal() && got.MergeStatus != api.WorkerMergeStatusPending {
					t.Fatalf("round ended as %s with merge status %q while its changes are only in its workspace", got.Status, got.MergeStatus)
				}
				testutil.FailErr(t, "open the kept file", os.Chmod(kept, 0o600))
				raw, err := os.ReadFile(kept)
				testutil.FailErr(t, "read the kept change", err)
				if string(raw) != edit {
					t.Fatalf("kept %q (round ended with %v)", raw, endErr)
				}
			})
		}
	}
}
