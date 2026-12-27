package worker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestClaimNextDoesNotProvisionBranch(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", dir)

	q := NewSQLServices(sqlDB, 4).Queue
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(testbaseline.DataDir(t, sqlDB), "source-content"), sourceledger.Timing{}).Baselines)
	q.Branches.SetWorkerWorkspaceManager(workspace.NewManager(filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{}))

	id, err := q.Enqueue(context.Background(), api.WorkerTask{ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath:   dir,
		WorkspaceRootID: "root-id",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
		AgentType:       "implementer",
		Prompt:          "Update main.go",
		Brief:           "Update main.go",
	})
	testutil.FailErr(t, "Enqueue", err)

	task, err := q.ClaimNext(context.Background(), ClaimRequest{
		ProjectID:       testdbseed.DefaultProjectID,
		ClaimedBy:       "test",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "ClaimNext", err)
	if task.ID != id {
		t.Fatalf("id=%q want %q", task.ID, id)
	}
	if strings.TrimSpace(task.WorkspaceRoot) != "" {
		t.Fatalf("WorkspaceRoot=%q want empty at ClaimNext", task.WorkspaceRoot)
	}
	if strings.TrimSpace(task.WorkspaceBaselinePath) != "" {
		t.Fatalf("baseline=%q want empty until branch materialization", task.WorkspaceBaselinePath)
	}
	testutil.FailErr(t, "update canonical before branch claim", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package claimed\n"), 0o644))

	claimed, err := q.Branches.ClaimWorkerBranch(context.Background(), id)
	testutil.FailErr(t, "ClaimWorkerBranch", err)
	if strings.TrimSpace(claimed.WorkspaceRoot) == "" {
		t.Fatal("ClaimWorkerBranch must set WorkspaceRoot")
	}
	if claimed.WorkspaceBaselinePath != "" || !workspace.BranchUsesCheckpoints(claimed.WorkspaceRoot) {
		t.Fatal("checkpoint worker must not bind a legacy baseline")
	}
	if _, err := os.Stat(claimed.WorkspaceRoot); err != nil {
		testutil.FailErr(t, "branch dir", err)
	}
	branchBytes, err := os.ReadFile(filepath.Join(claimed.WorkspaceRoot, "main.go"))
	testutil.FailErr(t, "read branch snapshot", err)
	if string(branchBytes) != "package claimed\n" {
		t.Fatalf("branch bytes = %q", branchBytes)
	}
	testutil.FailErr(t, "update canonical after branch claim", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package later\n"), 0o644))
	branchBytes, err = os.ReadFile(filepath.Join(claimed.WorkspaceRoot, "main.go"))
	testutil.FailErr(t, "read immutable branch snapshot", err)
	if string(branchBytes) != "package claimed\n" {
		t.Fatalf("branch drifted with canonical source: %q", branchBytes)
	}
	again, err := q.Branches.ClaimWorkerBranch(context.Background(), id)
	testutil.FailErr(t, "ClaimWorkerBranch idempotent", err)
	persisted, ok := q.reads.Get(id)
	if !ok || persisted.WorkspaceRoot != claimed.WorkspaceRoot || persisted.WorkspaceBaselinePath != "" {
		t.Fatalf("checkpoint workspace binding did not survive SQL read: %+v", persisted)
	}
	if again.WorkspaceRoot != claimed.WorkspaceRoot || again.WorkspaceBaselinePath != "" {
		t.Fatalf("idempotent root=%q want %q", again.WorkspaceRoot, claimed.WorkspaceRoot)
	}
}

func TestClaimWorkerBranchMountedViewSkipsBaselineTreeWalkAndExposesWorkspaceState(t *testing.T) {
	dir := t.TempDir()
	for i := range 25 {
		sub := filepath.Join(dir, "pkg", string(rune('a'+(i%5))))
		testutil.FailErr(t, "mkdir sub", os.MkdirAll(sub, 0o755))
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(sub, "file.go"), []byte("package sub\n"), 0o644))
	}
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", dir)

	mountedAdp := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterNFSDarwin,
		TargetOS:  runtime.GOOS,
		MountProbeFn: func(_ context.Context, _, _ string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonNone, "", nil
		},
	})
	sel := adapter.NewSelector(runtime.GOOS, mountedAdp, mountedAdp, adapter.NewEagerCopyAdapter())
	sel.BudgetFor = adaptertest.ZeroBudget
	sel.Confinement = fixtureConfinement{}
	wsMgr := workspace.NewManager(filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches"), sel, workspace.Filesystem{})

	q := NewSQLServices(sqlDB, 4).Queue
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(testbaseline.DataDir(t, sqlDB), "source-content"), sourceledger.Timing{}).Baselines)
	q.Branches.SetWorkerWorkspaceManager(wsMgr)

	id, err := q.Enqueue(t.Context(), api.WorkerTask{ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath:   dir,
		WorkspaceRootID: "root-id",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"pkg/a/file.go"}},
		AgentType:       "implementer",
		Prompt:          "Update pkg/a/file.go",
		Brief:           "Update pkg/a/file.go",
	})
	testutil.FailErr(t, "Enqueue", err)

	_, err = q.ClaimNext(t.Context(), ClaimRequest{
		ProjectID:       testdbseed.DefaultProjectID,
		ClaimedBy:       "test-mounted",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "ClaimNext", err)

	// 1. Canceled context leaves no ready workspace root and allows clean retry.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := q.Branches.ClaimWorkerBranch(canceledCtx, id); err == nil {
		t.Fatal("expected canceled ClaimWorkerBranch to fail")
	}

	// 2. Retry succeeds in O(selected roots) with 0 lower-directory ReadDir walks.
	claimed, err := q.Branches.ClaimWorkerBranch(t.Context(), id)
	testutil.FailErr(t, "ClaimWorkerBranch mounted retry", err)
	if claimed.WorkspaceRoot == "" || claimed.WorkspaceBaselinePath != "" {
		t.Fatalf("mounted checkpoint binding: root=%q baseline=%q", claimed.WorkspaceRoot, claimed.WorkspaceBaselinePath)
	}

	view := requireMountedView(t, sel, claimed.WorkspaceRoot)
	if stats := view.Core.Stats(); stats.LowerDirReads != 0 {
		t.Fatalf("expected 0 lower ReadDir walks across mounted ClaimWorkerBranch + baseline bind, got %d", stats.LowerDirReads)
	}

	meta, err := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(claimed.WorkspaceRoot))
	testutil.FailErr(t, "LoadJobMeta mounted worker branch", err)
	if meta.FormatVersion != workspace.JobMetaFormatV2 || meta.PreparationKind != adapter.PreparationMounted || meta.VisibilityMode != adapter.VisibilityLive || !meta.PendingGitInit {
		t.Fatalf("expected Format-v2 mounted live JobMeta, got %+v", meta)
	}

	snap, ok := workspace.BranchWorkspaceState(claimed.WorkspaceRoot)
	if !ok || snap.Readiness != claim.StateReady || snap.Adapter.AdapterID != adapter.AdapterNFSDarwin {
		t.Fatalf("unexpected branch workspace state: ok=%v snap=%+v", ok, snap)
	}
}

func TestUnreadableWorkspaceKindFailsCompletion(t *testing.T) {
	q := newTestQueue(t, 2, "proj-unreadable-complete", "sess-unreadable-complete")
	dir := t.TempDir()

	cases := []struct {
		name string
		kind api.WorkerWorkspaceKind
	}{
		{name: "unreadable", kind: api.WorkerWorkspaceKindUnreadable},
		{name: "empty", kind: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := &api.WorkerTask{
				ID:            "job-" + tc.name,
				ProjectID:     "proj-unreadable-complete",
				WorkspaceKind: tc.kind,
				WorkerFolders: api.WorkerFolders{WorkspaceRoot: dir},
			}
			_, err := q.Branches.prepareCompletion(t.Context(), task, &api.WorkerResult{
				Status:  string(api.WorkerSummaryStatusComplete),
				Summary: "done",
			})
			if err == nil {
				t.Fatalf("prepareCompletion(%q) succeeded, want error", tc.kind)
			}
		})
	}

	t.Run("corrupt_scope_from_row", func(t *testing.T) {
		id, err := q.EnqueueWithProjectID(t.Context(), "proj-unreadable-complete", api.WorkerTask{
			ParentSessionID: "sess-unreadable-complete",
			AgentType:       "explorer",
			Prompt:          "work",
			Brief:           "work",
			Scope:           &api.TaskScope{Mode: api.TaskScopeModeRead},
		})
		if err != nil {
			t.Fatalf("EnqueueWithProjectID: %v", err)
		}
		if _, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET scope_json = '{bad' WHERE id = ?`, id); err != nil {
			t.Fatalf("corrupt scope_json: %v", err)
		}
		task, ok := q.store.getTask(t.Context(), id)
		if !ok || task == nil {
			t.Fatalf("Get(%q) missing", id)
		}
		if task.WorkspaceKind != api.WorkerWorkspaceKindUnreadable {
			t.Fatalf("WorkspaceKind = %q, want %q", task.WorkspaceKind, api.WorkerWorkspaceKindUnreadable)
		}
		_, err = q.Branches.prepareCompletion(t.Context(), task, &api.WorkerResult{
			Status:  string(api.WorkerSummaryStatusComplete),
			Summary: "done",
		})
		if err == nil {
			t.Fatalf("prepareCompletion on corrupt scope succeeded, want error")
		}
	})
}

func TestUnreadableWorkspaceKindKeepsChangesUnsavedAndHeld(t *testing.T) {
	q := newTestQueue(t, 2, "proj-unreadable-keep", "sess-unreadable-keep")
	dir := t.TempDir()

	cases := []struct {
		name string
		kind api.WorkerWorkspaceKind
	}{
		{name: "unreadable", kind: api.WorkerWorkspaceKindUnreadable},
		{name: "empty", kind: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			task := &api.WorkerTask{
				ID:            "job-keep-" + tc.name,
				ProjectID:     "proj-unreadable-keep",
				WorkspaceKind: tc.kind,
				WorkerFolders: api.WorkerFolders{WorkspaceRoot: dir},
			}
			kept := q.Branches.keepChanges(t.Context(), task)
			if kept.unsaved == nil {
				t.Fatalf("keepChanges(%q).unsaved = nil, want non-nil error", tc.kind)
			}
			if !kept.held {
				t.Fatalf("keepChanges(%q).held = false, want true", tc.kind)
			}
		})
	}
}
