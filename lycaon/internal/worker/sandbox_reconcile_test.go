package worker_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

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

	removed, err := worker.ReconcileProjectSandboxes(context.Background(), sandboxRoot, primary, nil, loadTasks(tasks), nil)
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

// The kept changes of a round that failed stay on disk until they landed or were
// refused, whatever holds them up.
func TestReconcileProjectSandboxesRetainsEveryOpenResult(t *testing.T) {
	for _, status := range api.AllWorkerMergeStatusValues() {
		t.Run(string(status), func(t *testing.T) {
			sandboxRoot, primary := t.TempDir(), t.TempDir()
			tree := enginepaths.JobBranchDir(sandboxRoot, primary, "failed")
			testutil.FailErr(t, "create the tree", os.MkdirAll(tree, 0o755))
			tasks := []api.WorkerTask{{
				ID: "failed", Status: api.WorkerStatusFailed, WorkspaceRoot: tree, WorkspaceOverlayPath: tree,
				Scope: writeScope(), MergeStatus: status,
			}}
			removed, err := worker.ReconcileProjectSandboxes(t.Context(), sandboxRoot, primary, nil, loadTasks(tasks), nil)
			testutil.FailErr(t, "ReconcileProjectSandboxes", err)
			if kept := removed == 0; kept != status.IsInFlight() {
				t.Errorf("tree kept = %v, want %v", kept, status.IsInFlight())
			}
		})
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

	removed, err := worker.ReconcileProjectSandboxes(context.Background(), sandboxRoot, primary, nil, loadTasks(tasks), nil)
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

	removed, err := worker.ReconcileProjectSandboxes(context.Background(), sandboxRoot, primary, nil, loadTasks(tasks), lanes)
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

func TestActiveSandboxBranches(t *testing.T) {
	tasks := []api.WorkerTask{
		{ID: "live-run", Status: api.WorkerStatusRunning, WorkspaceRoot: "/tmp/w1", Scope: writeScope()},
		{ID: "await-promote", Status: api.WorkerStatusComplete, WorkspaceRoot: "/tmp/w2", Scope: writeScope(), MergeStatus: api.WorkerMergeStatusPending},
		{ID: "merged", Status: api.WorkerStatusComplete, WorkspaceRoot: "/tmp/w3", Scope: writeScope(), MergeStatus: api.WorkerMergeStatusMerged},
		{ID: "failed", Status: api.WorkerStatusFailed, WorkspaceRoot: "/tmp/w4", Scope: writeScope()},
		{ID: "read-only", Status: api.WorkerStatusRunning, WorkspaceRoot: "/tmp/w5", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}},
	}
	got := worker.ActiveSandboxBranches(tasks)
	for _, id := range []string{"live-run", "await-promote", "w1", "w2"} {
		if _, ok := got[id]; !ok {
			t.Fatalf("ActiveSandboxBranches missing %q: %v", id, got)
		}
	}
	for _, id := range []string{"merged", "failed", "read-only", "w3", "w4", "w5"} {
		if _, ok := got[id]; ok {
			t.Fatalf("ActiveSandboxBranches should not retain %q: %v", id, got)
		}
	}
}

func writeScope() *api.TaskScope {
	return &api.TaskScope{Mode: api.TaskScopeModeWrite}
}

func TestTaskRootRefsUsesBranchSnapshotAfterProjectRename(t *testing.T) {
	ctx := t.Context()
	reg := projecttest.NewRegistry(t)
	p, err := reg.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{
		{Path: t.TempDir(), Label: "app"}, {Path: t.TempDir(), Label: "docs"},
	}})
	testutil.FailErr(t, "create project", err)
	roots := project.RootRefsFrom(p)
	mgr := workspace.NewManager(filepath.Join(t.TempDir(), "branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	binding, _, err := mgr.CreateWorkerWorkspaceFromSources(ctx, roots, roots, roots[0].ID, "job-1")
	testutil.FailErr(t, "create workspace", err)
	renamed := "manuals"
	_, err = reg.PatchRoot(ctx, p.ID, roots[1].ID, project.PatchRootParams{Label: &renamed})
	testutil.FailErr(t, "rename root", err)

	refs := worker.TaskRootRefs(ctx, &api.WorkerTask{ProjectID: p.ID, WorkspaceRoot: binding.Root}, reg)
	if len(refs) != 2 || refs[1].Label != "docs" || refs[1].ID != roots[1].ID {
		t.Fatalf("refs = %+v", refs)
	}
}
