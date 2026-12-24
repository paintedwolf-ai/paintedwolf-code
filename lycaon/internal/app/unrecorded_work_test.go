package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/scanning"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
)

// Work on disk that the store has no record of may belong to a newer copy of
// the store, so only a record that its subject ended or was removed frees it.
func TestReconcileKeepsWorkTheStoreHasNoRecordOf(t *testing.T) {
	const openWorker = "worker-open"
	for _, state := range []struct {
		name    string
		prepare func(t *testing.T, database *db.Store, attached string)
		fails   bool
	}{
		{name: "new store", prepare: func(*testing.T, *db.Store, string) {}},
		{name: "older copy", prepare: func(t *testing.T, database *db.Store, attached string) {
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, attached)
			testdbseed.InsertSession(t, database, "chat", testdbseed.DefaultProjectID)
			_, err := database.ExecContext(t.Context(), `
				INSERT INTO workers (id, project_id, session_id, name, agent_type, scope_mode, operation_id, created_at, updated_at)
				VALUES (?, ?, 'chat', 'open', 'implementer', 'write', 'create', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
				openWorker, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "insert worker", err)
			_, err = database.ExecContext(t.Context(), `
				INSERT INTO worker_workspace_preparations (worker_id, generation, preparation_ref, binding_generation, operation_id, created_at)
				VALUES (?, 1, ?, 1, 'prepare', '2026-01-01T00:00:00Z')`, openWorker, "/branches/"+openWorker+".1")
			testutil.FailErr(t, "insert lane", err)
		}},
		{name: "unreadable store", fails: true, prepare: func(t *testing.T, database *db.Store, _ string) {
			testutil.FailErr(t, "close store", database.Close())
		}},
	} {
		t.Run(state.name, func(t *testing.T) {
			root, attached, detached := t.TempDir(), t.TempDir(), t.TempDir()
			database := testdbfixture.OpenPath(t, filepath.Join(root, "store.db"))
			workers := workerruntime.New(database, nil, worker.WorkersConfig{})
			workers.BranchRoot = enginepaths.WorkerBranchesRootUnder(root)
			builder := &serveBuilder{
				scanning: &scanning.Runtime{Store: scan.NewSQLStore(database)}, workerRuntime: workers,
				storage: persistence.Runtime{
					Database: database, Directory: root, Projects: project.NewSQLRegistry(database),
					Claim: testdbfixture.ClaimStore(t, filepath.Join(root, "store.db")),
				},
			}

			paths := []string{
				filepath.Join(root, "projects", "unlisted", "work"),
				filepath.Join(root, "projects", "unlisted", scan.ScanResultSpillDir, "newer-scan.json"),
				filepath.Join(root, "drafts", "unlisted", "work"),
			}
			for _, dir := range []string{attached, detached} {
				checkpoints := enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(root), dir)
				paths = append(paths, filepath.Join(checkpoints, "anchors", "newer-chat", "message", "blob"))
				for _, tree := range []string{"newer-job", "newer-worker.1", openWorker + ".2"} {
					branch := enginepaths.JobBranchDir(workers.BranchRoot, dir, tree)
					paths = append(paths, filepath.Join(branch, "work"), filepath.Join(enginepaths.MetaDirForBranchRoot(branch), "state"))
				}
				paths = append(paths, filepath.Join(enginepaths.MetaDirForBranchRoot(enginepaths.JobBranchDir(workers.BranchRoot, dir, "meta-only")), "state"))
			}
			for _, path := range paths {
				testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o700))
				testutil.FailErr(t, "write work", os.WriteFile(path, []byte("work"), 0o600))
			}

			state.prepare(t, database, attached)
			if err := reconcileStoreCoupledStorage(builder, t.Context()); (err != nil) != state.fails {
				t.Fatalf("reconcile = %v, want failure %t", err, state.fails)
			}
			for _, path := range paths {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("unrecorded work was removed: %v", err)
				}
			}
		})
	}
}
