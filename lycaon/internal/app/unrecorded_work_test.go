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
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
)

func reconcileBuilder(t *testing.T, root string) *serveBuilder {
	t.Helper()
	database := testdbfixture.OpenPath(t, filepath.Join(root, "store.db"))
	workers := workerruntime.New(database, nil, worker.WorkersConfig{})
	workers.BranchRoot = enginepaths.WorkerBranchesRootUnder(root)
	return &serveBuilder{
		scanning: &scanning.Runtime{Store: scan.NewSQLStore(database)}, workerRuntime: workers,
		storage: persistence.Runtime{
			Database: database, Directory: root, Projects: project.NewSQLRegistry(database),
			Claim: testdbfixture.ClaimStore(t, filepath.Join(root, "store.db")),
		},
	}
}

func writeWork(t *testing.T, paths []string) {
	t.Helper()
	for _, path := range paths {
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write work", os.WriteFile(path, []byte("work"), 0o600))
	}
}

// Work on disk that the store has no record of may belong to a newer copy of
// the store, so only the record of what was let go frees it.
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
			builder := reconcileBuilder(t, root)
			database, workers := builder.storage.Database, builder.workerRuntime

			paths := []string{
				filepath.Join(project.PathKeyedHostDataDir(root, detached), scan.ScanResultSpillDir, "newer-scan.json"),
			}
			var recorded []string
			for _, dir := range []string{attached, detached} {
				checkpoints := enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(root), dir)
				paths = append(paths, filepath.Join(checkpoints, "anchors", "newer-chat", "message", "blob"))
				for _, tree := range []string{"newer-job", "newer-worker.1", openWorker + ".2"} {
					branch := enginepaths.JobBranchDir(workers.BranchRoot, dir, tree)
					writeWork(t, []string{filepath.Join(branch, "work")})
					testbaseline.SettledPreparation(t, dir, branch)
					recorded = append(recorded, filepath.Join(branch, "work"), filepath.Join(enginepaths.MetaDirForBranchRoot(branch), "state.json"))
				}
				paths = append(paths, filepath.Join(enginepaths.MetaDirForBranchRoot(enginepaths.JobBranchDir(workers.BranchRoot, dir, "meta-only")), "state"))
			}
			writeWork(t, paths)
			paths = append(paths, recorded...)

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

// Deleting a project removes its records by cascade, and each of them frees
// the files kept for it. The record of that goes with the files.
func TestReconcileRemovesWorkOfRemovedRecords(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	builder := reconcileBuilder(t, root)
	database, branchRoot := builder.storage.Database, builder.workerRuntime.BranchRoot
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, dir)
	testdbseed.InsertSession(t, database, "chat", testdbseed.DefaultProjectID)
	testdbseed.InsertWorkerJob(t, database, "job", "job-chat")
	for _, insert := range []string{
		`INSERT INTO workers (id, project_id, session_id, name, agent_type, scope_mode, operation_id, created_at, updated_at)
		 SELECT 'worker', project_id, id, 'worker', 'implementer', 'write', 'create', created_at, created_at FROM sessions WHERE id = 'chat'`,
		`INSERT INTO code_scans (id, canonical_path, categories_json, reuse_key, created_at)
		 SELECT 'scan', path, '[]', '', added_at FROM project_roots WHERE kind != 'outside'`,
	} {
		_, err := database.ExecContext(t.Context(), insert)
		testutil.FailErr(t, "insert record", err)
	}
	_, err := database.ExecContext(t.Context(), `
		INSERT INTO worker_workspace_preparations (worker_id, generation, preparation_ref, binding_generation, operation_id, created_at)
		VALUES ('worker', 1, ?, 1, 'prepare', '2026-01-01T00:00:00Z')`, enginepaths.JobBranchDir(branchRoot, dir, "lane"))
	testutil.FailErr(t, "insert lane", err)
	paths := []string{
		filepath.Join(enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(root), dir), "anchors", "chat", "message", "blob"),
		filepath.Join(enginepaths.JobBranchDir(branchRoot, dir, "job"), "work"),
		filepath.Join(enginepaths.JobBranchDir(branchRoot, dir, "lane"), "work"),
		filepath.Join(project.PathKeyedHostDataDir(root, dir), scan.ScanResultSpillDir, "scan.json"),
	}
	writeWork(t, paths)
	for _, worker := range []string{"job", "lane"} {
		testbaseline.SettledPreparation(t, dir, enginepaths.JobBranchDir(branchRoot, dir, worker))
	}
	testutil.FailErr(t, "reconcile while recorded", reconcileStoreCoupledStorage(builder, t.Context()))
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("recorded work was removed: %v", err)
		}
	}
	_, err = database.ExecContext(t.Context(), `DELETE FROM projects WHERE id = ?`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "delete project", err)
	testutil.FailErr(t, "reconcile after removal", reconcileStoreCoupledStorage(builder, t.Context()))
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("work of a removed record remains at %s: %v", path, err)
		}
	}
	var left int
	testutil.FailErr(t, "count released files", database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM released_files`).Scan(&left))
	if left != 0 {
		t.Errorf("%d records outlive their files", left)
	}
}
