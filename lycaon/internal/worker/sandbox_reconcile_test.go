package worker_test

import (
	"context"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func loadTasks(tasks []api.WorkerTask) func(context.Context) ([]api.WorkerTask, error) {
	return func(context.Context) ([]api.WorkerTask, error) { return tasks, nil }
}

func settleSandbox(branchRoot string) workspace.SandboxSettler {
	manager := workspace.NewManager(branchRoot, adapter.NewSelector("", nil, nil, adapter.NewEagerCopyAdapter()), workspace.Filesystem{})
	return func(ctx context.Context, hold *workspace.BranchHold) (workspace.RemovalConsent, error) {
		return manager.SettleForRemoval(ctx, hold, nil)
	}
}

func TestReconcileProjectSandboxesRetainsActiveWriteSandboxes(t *testing.T) {
	sandboxRoot := t.TempDir()
	primary := t.TempDir()
	live := enginepaths.JobBranchDir(sandboxRoot, primary, "live-run")
	merged := enginepaths.JobBranchDir(sandboxRoot, primary, "merged")
	for _, dir := range []string{live, merged} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			testutil.FailErr(t, "mkdir sandbox", err)
		}
	}

	tasks := []api.WorkerTask{
		{ID: "live-run", Status: api.WorkerStatusRunning, WorkspaceRoot: live, Scope: writeScope()},
		{ID: "merged", Status: api.WorkerStatusComplete, WorkspaceRoot: merged, Scope: writeScope(), MergeStatus: api.WorkerMergeStatusMerged},
	}

	removed, err := worker.ReconcileProjectSandboxes(context.Background(), sandboxRoot, primary, settleSandbox(sandboxRoot), loadTasks(tasks), nil)
	testutil.FailErr(t, "ReconcileProjectSandboxes", err)
	if removed != 1 {
		t.Fatalf("removed = %d want 1 terminal sandbox", removed)
	}
	if _, err := os.Stat(live); err != nil {
		testutil.FailErr(t, "live sandbox", err)
	}
	if _, err := os.Stat(merged); !os.IsNotExist(err) {
		t.Fatal("merged sandbox should be removed")
	}
}

func TestReconcileProjectSandboxesRetainsWorkersFromOtherProjectID(t *testing.T) {
	sandboxRoot := t.TempDir()
	primary := t.TempDir()
	live := enginepaths.JobBranchDir(sandboxRoot, primary, "live-run")
	if err := os.MkdirAll(live, 0o755); err != nil {
		testutil.FailErr(t, "mkdir sandbox", err)
	}

	tasks := []api.WorkerTask{{
		ID:            "live-run",
		ProjectID:     "other-project-id",
		Status:        api.WorkerStatusRunning,
		WorkspacePath: primary,
		WorkspaceRoot: live,
		Scope:         writeScope(),
	}}

	removed, err := worker.ReconcileProjectSandboxes(context.Background(), sandboxRoot, primary, settleSandbox(sandboxRoot), loadTasks(tasks), nil)
	testutil.FailErr(t, "ReconcileProjectSandboxes", err)
	if removed != 0 {
		t.Fatalf("removed = %d want 0 when active write worker retains sandbox", removed)
	}
	if _, err := os.Stat(live); err != nil {
		testutil.FailErr(t, "live sandbox", err)
	}
}

// An open worker's current lane and the lane a pending result names survive
// reconciliation although no job is named for them; a lane no state names is
// removed.
func TestReconcileProjectSandboxesRetainsWorkerLanes(t *testing.T) {
	sandboxRoot := t.TempDir()
	primary := t.TempDir()
	current := enginepaths.JobBranchDir(sandboxRoot, primary, "worker-a.2")
	pending := enginepaths.JobBranchDir(sandboxRoot, primary, "worker-a.1")
	stale := enginepaths.JobBranchDir(sandboxRoot, primary, "worker-b.1")
	for _, dir := range []string{current, pending, stale} {
		testutil.FailErr(t, "mkdir lane", os.MkdirAll(dir, 0o755))
	}
	tasks := []api.WorkerTask{{
		ID: "job-1", Status: api.WorkerStatusComplete, WorkspaceRoot: pending, Scope: writeScope(), MergeStatus: api.WorkerMergeStatusPending,
	}}
	lanes := func(context.Context) ([]string, error) { return []string{current}, nil }

	removed, err := worker.ReconcileProjectSandboxes(context.Background(), sandboxRoot, primary, settleSandbox(sandboxRoot), loadTasks(tasks), lanes)
	testutil.FailErr(t, "ReconcileProjectSandboxes", err)
	if removed != 1 {
		t.Fatalf("removed = %d want only the unnamed lane", removed)
	}
	for _, kept := range []string{current, pending} {
		if _, err := os.Stat(kept); err != nil {
			testutil.FailErr(t, "retained lane", err)
		}
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("a lane no state names should be removed")
	}
}
