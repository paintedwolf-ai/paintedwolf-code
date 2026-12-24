package worker_test

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func endedBranches(ended ...string) workspace.EndedBranches {
	return func(_ context.Context, names []string) (map[string]struct{}, error) {
		out := map[string]struct{}{}
		for _, name := range names {
			if slices.Contains(ended, name) {
				out[name] = struct{}{}
			}
		}
		return out, nil
	}
}

func loadTasks(tasks []api.WorkerTask) func(context.Context) ([]api.WorkerTask, error) {
	return func(context.Context) ([]api.WorkerTask, error) { return tasks, nil }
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

	removed, err := worker.ReconcileProjectSandboxes(context.Background(), sandboxRoot, primary, nil, loadTasks(tasks), endedBranches())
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

	removed, err := worker.ReconcileProjectSandboxes(context.Background(), sandboxRoot, primary, nil, loadTasks(tasks), endedBranches())
	testutil.FailErr(t, "ReconcileProjectSandboxes", err)
	if removed != 0 {
		t.Fatalf("removed = %d want 0 when active write worker retains sandbox", removed)
	}
	if _, err := os.Stat(live); err != nil {
		testutil.FailErr(t, "live sandbox", err)
	}
}

// Only a lane its worker left is removed. It stays while a pending result names
// it, and so does a lane nothing is known of.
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

	removed, err := worker.ReconcileProjectSandboxes(context.Background(), sandboxRoot, primary, nil, loadTasks(tasks), endedBranches("worker-a.1", "worker-b.1"))
	testutil.FailErr(t, "ReconcileProjectSandboxes", err)
	if removed != 1 {
		t.Fatalf("removed = %d want only the lane left behind", removed)
	}
	for _, kept := range []string{current, pending} {
		if _, err := os.Stat(kept); err != nil {
			testutil.FailErr(t, "retained lane", err)
		}
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("a lane left behind should be removed")
	}
}
