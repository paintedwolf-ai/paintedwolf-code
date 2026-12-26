package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRestartRequiresEveryLandedFile(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "partial.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	data, project := testbaseline.DataDir(t, database), t.TempDir()
	root := enginepaths.WorkerBranchesRootUnder(data)
	q := New(database, nil, worker.WorkersConfig{}).Queue
	id, err := q.EnqueueWithProjectID(ctx, testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent", AgentType: "implementer", Prompt: "Edit", Brief: "Edit", ExecutionTarget: api.ExecutionTargetLocal,
		WorkspacePath: project, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	})
	testutil.FailErr(t, "enqueue", err)
	dir := enginepaths.JobBranchDir(root, project, id)
	testutil.FailErr(t, "make folder", os.MkdirAll(dir, 0o755))
	testbaseline.RecordBranch(t, "root", project, dir)
	baseline := testbaseline.Durable(t, "root", database, id, dir)
	baseID, err := workspacebaseline.ID(baseline)
	testutil.FailErr(t, "baseline ID", err)
	write := func(folder, name string) {
		t.Helper()
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(folder, name), []byte(name), 0o600))
	}
	write(dir, "first")
	write(dir, "second")
	roots, err := workspace.LoadBranchRoots(dir)
	testutil.FailErr(t, "read branch roots", err)
	store := sourceledger.New(database, filepath.Join(data, "source-content"), sourceledger.Timing{}).Baselines
	overlay, err := store.CaptureOverlay(ctx, id, baseline, roots, dir)
	testutil.FailErr(t, "seal changes", err)
	if overlay.Changed != 2 {
		t.Fatalf("sealed %d files, want both", overlay.Changed)
	}
	overlayID, err := workspacebaseline.ID(overlay.Path)
	testutil.FailErr(t, "overlay ID", err)
	rel, err := filepath.Rel(data, dir)
	testutil.FailErr(t, "stored path", err)
	write(project, "first")
	_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', merge_status = 'merged',
		workspace_relpath = ?, workspace_baseline_id = ?, workspace_overlay_id = ? WHERE id = ?`, rel, baseID, overlayID, id)
	testutil.FailErr(t, "record partial landing as merged", err)

	reopen := func() string {
		t.Helper()
		engine := New(database, nil, worker.WorkersConfig{})
		engine.BranchRoot = root
		engine.Workspace = workspace.NewManager(root, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
		engine.Queue.Branches.SetWorkerWorkspaceManager(engine.Workspace)
		_, err := engine.ReconcileWorkerSandboxes(ctx, []string{project})
		testutil.FailErr(t, "restart", err)
		task, ok, err := engine.Tasks.ReadTask(ctx, id)
		if err != nil || !ok {
			t.Fatalf("reopen job: found=%v err=%v", ok, err)
		}
		return task.WorkspaceRoot
	}
	if got := reopen(); got != dir {
		t.Fatalf("missing file lost its folder binding: %q", got)
	}
	body, err := os.ReadFile(filepath.Join(dir, "second"))
	if err != nil || string(body) != "second" {
		t.Fatalf("unlanded file: %q, %v", body, err)
	}
	write(project, "second")
	if got := reopen(); got != "" {
		t.Fatalf("fully landed folder still bound: %q", got)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fully landed tree not removed: %v", err)
	}
}
