package workerruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSandboxReconciliationPreservesDetachedDurableWorker(t *testing.T) {
	database := testdbfixture.Open(t, "reconcile.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	runtime := New(database, nil, worker.WorkersConfig{})
	runtime.BranchRoot = enginepaths.WorkerBranchesRootUnder(testbaseline.DataDir(t, database))
	detached, current := t.TempDir(), t.TempDir()
	id, err := runtime.Queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{ParentSessionID: "parent", AgentType: "implementer", Prompt: "Inspect source", Brief: "Inspect source", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "enqueue retained worker", err)
	retained := enginepaths.JobBranchDir(runtime.BranchRoot, detached, "lane.1")
	rel, err := filepath.Rel(filepath.Dir(runtime.BranchRoot), retained)
	testutil.FailErr(t, "relative branch", err)
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_relpath = ?, status = 'failed' WHERE id = ?`, rel, id)
	testutil.FailErr(t, "bind detached worker", err)
	orphan := enginepaths.JobBranchDir(runtime.BranchRoot, detached, "orphan")
	for _, dir := range []string{retained, orphan} {
		testutil.FailErr(t, "create sandbox", os.MkdirAll(dir, 0755))
		testutil.FailErr(t, "write sandbox evidence", os.WriteFile(filepath.Join(dir, "evidence.txt"), []byte("worker evidence"), 0600))
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := runtime.ReconcileWorkerSandboxes(canceled, []string{detached}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled reconciliation returned %v", err)
	}
	for _, dir := range []string{retained, orphan} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("failed reconciliation removed %s: %v", dir, err)
		}
	}
	removed, err := runtime.ReconcileWorkerSandboxes(t.Context(), []string{current})
	testutil.FailErr(t, "reconcile detached root", err)
	if removed == 0 {
		t.Fatal("detached orphan sandboxes were retained")
	}
	content, err := os.ReadFile(filepath.Join(retained, "evidence.txt"))
	testutil.FailErr(t, "read retained worker evidence", err)
	if string(content) != "worker evidence" {
		t.Fatalf("retained evidence changed: %q", content)
	}
	for _, dir := range []string{orphan} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("detached orphan remains at %s: %v", dir, err)
		}
	}
	if task, ok, err := runtime.Tasks.ReadTask(t.Context(), id); err != nil || !ok || task.ID != id || task.WorkspaceRoot != retained {
		t.Fatalf("worker after cleanup: %+v err=%v", task, err)
	}
	removed, err = runtime.ReconcileWorkerSandboxes(t.Context(), []string{current})
	testutil.FailErr(t, "repeat reconciliation", err)
	if removed != 0 {
		t.Fatalf("repeat reconciliation removed %d paths", removed)
	}

	// Durable references are required before deleting any snapshotted sandbox.
	unresolved := enginepaths.JobBranchDir(runtime.BranchRoot, current, "unresolved")
	testutil.FailErr(t, "create unresolved sandbox", os.MkdirAll(unresolved, 0755))
	testutil.FailErr(t, "close unavailable durable queue", database.Close())
	if _, err := runtime.ReconcileWorkerSandboxes(t.Context(), []string{current}); err == nil {
		t.Fatal("unavailable durable queue authorized sandbox cleanup")
	}
	for _, dir := range []string{retained, unresolved} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("failed durable lookup removed %s: %v", dir, err)
		}
	}
}

func TestProjectOpenKeepsOnlyReferencedWorkerFolders(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "reopen.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	root := enginepaths.WorkerBranchesRootUnder(testbaseline.DataDir(t, database))
	project := t.TempDir()
	for _, status := range []api.WorkerStatus{api.WorkerStatusFailed, api.WorkerStatusCanceled, api.WorkerStatusComplete} {
		for _, keep := range []bool{false, true} {
			q := New(database, nil, worker.WorkersConfig{}).Queue
			id, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{ParentSessionID: "parent", AgentType: "implementer", Prompt: "Inspect source", Brief: "Inspect source", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "enqueue job", err)
			dir := enginepaths.JobBranchDir(root, project, id)
			testutil.FailErr(t, "create branch", os.MkdirAll(dir, 0o755))
			testutil.FailErr(t, "record evidence", os.WriteFile(filepath.Join(dir, "edit"), []byte(id), 0o600))
			rel, err := filepath.Rel(filepath.Dir(root), dir)
			testutil.FailErr(t, "relative branch", err)
			_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status = ?, merge_status = 'aborted', workspace_relpath = CASE WHEN ? THEN ? END WHERE id = ?`, status, keep, rel, id)
			testutil.FailErr(t, "record settlement", err)
			for start := range 2 {
				engine := New(database, nil, worker.WorkersConfig{})
				engine.BranchRoot = root
				removed, err := engine.ReconcileWorkerSandboxes(ctx, []string{project})
				want := 0
				if !keep && start == 0 {
					want = 1
				}
				if err != nil || removed != want {
					t.Fatalf("%s keep=%v start=%d removed=%d err=%v", status, keep, start, removed, err)
				}
				raw, err := os.ReadFile(filepath.Join(dir, "edit"))
				if keep && (err != nil || string(raw) != id) || !keep && !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("%s keep=%v start=%d bytes=%q err=%v", status, keep, start, raw, err)
				}
			}
		}
	}
}
