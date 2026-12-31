package worker

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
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
	checkpoints, formatErr := workspace.BranchUsesCheckpoints(claimed.WorkspaceRoot)
	testutil.FailErr(t, "read folder format", formatErr)
	if claimed.WorkspaceBaselinePath != "" || !checkpoints {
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
			_, err := q.Branches.prepareCompletion(t.Context(), task, true)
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
		if _, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET scope_json = '[]' WHERE id = ?`, id); err != nil {
			t.Fatalf("corrupt scope_json: %v", err)
		}
		task, ok := q.store.getTask(t.Context(), id)
		if !ok || task == nil {
			t.Fatalf("Get(%q) missing", id)
		}
		if task.WorkspaceKind != api.WorkerWorkspaceKindUnreadable {
			t.Fatalf("WorkspaceKind = %q, want %q", task.WorkspaceKind, api.WorkerWorkspaceKindUnreadable)
		}
		_, err = q.Branches.prepareCompletion(t.Context(), task, true)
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
			kept := q.Branches.keepChanges(t.Context(), task, false)
			if kept.unsaved == nil {
				t.Fatalf("keepChanges(%q).unsaved = nil, want non-nil error", tc.kind)
			}
			if !kept.held {
				t.Fatalf("keepChanges(%q).held = false, want true", tc.kind)
			}
		})
	}
}

func TestReadTaskCarriesRunningPreparationForOwnFolderJobs(t *testing.T) {
	q := newTestQueue(t, 2, "proj-prep", "sess-prep")
	id, err := q.EnqueueWithProjectID(t.Context(), "proj-prep", api.WorkerTask{
		ParentSessionID: "sess-prep",
		AgentType:       "explorer",
		Prompt:          "inspect",
		Brief:           "inspect",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeRead},
		WorkerFolders:   api.WorkerFolders{IsolatedWorkspace: true},
	})
	testutil.FailErr(t, "enqueue isolated reader", err)
	task, ok, err := q.reads.ReadTask(t.Context(), id)
	testutil.FailErr(t, "initial ReadTask", err)
	if !ok || task == nil || task.WorkspaceKind != api.WorkerWorkspaceKindOwnFolder {
		t.Fatalf("initial ReadTask = (%+v, %v), want own_folder", task, ok)
	}
	baseCtx := t.Context()
	prepCtx, stop := q.Branches.withWorkspacePreparation(baseCtx, task)
	defer stop()
	if prepCtx == baseCtx {
		t.Fatal("withWorkspacePreparation did not attach reporter for isolated read-only job")
	}
	projectTask := &api.WorkerTask{ID: "j-proj", WorkspaceKind: api.WorkerWorkspaceKindProject}
	projCtx, stopProj := q.Branches.withWorkspacePreparation(baseCtx, projectTask)
	defer stopProj()
	if projCtx != baseCtx {
		t.Fatal("withWorkspacePreparation attached reporter for project-reading job")
	}
	q.Branches.mu.Lock()
	q.Branches.preparations[id] = api.WorkspacePreparation{Strategy: api.WorkspaceProvisionStrategy("copy"), Stage: "copying", Files: 3, Bytes: 120}
	q.Branches.mu.Unlock()

	live, ok, err := q.reads.ReadTask(t.Context(), id)
	testutil.FailErr(t, "ReadTask during preparation", err)
	if !ok || live == nil || live.WorkspacePreparation == nil || live.WorkspacePreparation.Stage != "copying" {
		t.Fatalf("ReadTask during preparation = %+v, want stage=copying", live)
	}
	stop()
	after, ok, err := q.reads.ReadTask(t.Context(), id)
	testutil.FailErr(t, "ReadTask after stop", err)
	if !ok || after == nil || after.WorkspacePreparation != nil {
		t.Fatalf("ReadTask after stop still had preparation: %+v", after)
	}
}

func TestTaskEnqueueOutputWorkspaceKindMatrix(t *testing.T) {
	scope := project.ProjectScope{ProjectID: "proj-1", WorkspacePath: t.TempDir()}
	cases := []struct {
		name string
		task api.WorkerTask
		want string
	}{
		{
			name: "project",
			task: api.WorkerTask{ID: "j1", AgentType: "explorer", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkspaceKind: api.WorkerWorkspaceKindProject},
			want: "primary",
		},
		{
			name: "write own folder",
			task: api.WorkerTask{ID: "j2", AgentType: "implementer", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder},
			want: "private_snapshot",
		},
		{
			name: "isolated read-only own folder",
			task: api.WorkerTask{ID: "j3", AgentType: "explorer", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkerFolders: api.WorkerFolders{IsolatedWorkspace: true}, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder},
			want: "private_snapshot",
		},
		{
			name: "reviewed state",
			task: api.WorkerTask{ID: "j4", AgentType: "reviewer", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, ReviewOf: "res-1", WorkspaceKind: api.WorkerWorkspaceKindReviewedState},
			want: "reviewed_state",
		},
		{
			name: "unreadable",
			task: api.WorkerTask{ID: "j5", AgentType: "explorer", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkspaceKind: api.WorkerWorkspaceKindUnreadable},
			want: "unreadable",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := taskEnqueueOutput(tools.ToolContext{}, scope, StartedWorker{Task: tc.task, Worker: "worker-1"})
			testutil.FailErr(t, "taskEnqueueOutput", err)
			var receipt map[string]any
			testutil.FailErr(t, "unmarshal receipt", json.Unmarshal([]byte(raw), &receipt))
			if receipt["workspace_kind"] != tc.want {
				t.Fatalf("workspace_kind = %v, want %q", receipt["workspace_kind"], tc.want)
			}
		})
	}
}

func TestUnreadableRoundScopePreservesWorkspaceAndRejectsEarlierEvidence(t *testing.T) {
	for _, damage := range []string{`[]`, `{"mode":"typo"}`} {
		t.Run(damage, func(t *testing.T) { testDamagedRound(t, damage) })
	}
}
func testDamagedRound(t *testing.T, damage string) {
	for _, path := range []string{"claim and enrich", "report", "retention", "cancel without inspection", "cancel after inspection", "cancel with edits"} {
		t.Run(path, func(t *testing.T) {
			f := newLayeredWorkerFixture(t, nil)
			claimed := f.claim(t)
			q := f.queue
			_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET scope_json=? WHERE id=?`, damage, claimed.ID)
			testutil.FailErr(t, "damage scope after binding", err)
			task, ok, err := q.store.readTask(t.Context(), claimed.ID)
			testutil.FailErr(t, "read bound task", err)
			if !ok || task.WorkspaceKind != api.WorkerWorkspaceKindUnreadable || task.WorkspaceRoot == "" {
				t.Fatalf("lost unreadable binding: %+v", task)
			}
			switch path {
			case "claim and enrich":
				if _, err := q.Branches.ClaimWorkerBranch(t.Context(), task.ID); !errors.Is(err, ErrWorkerBranchClaimFailed) {
					t.Fatalf("branch admission: %v", err)
				}
				service := workerworkspace.New(nil, nil, nil)
				service.SetTasks(q.reads)
				service.SetBranches(q.Branches)
				out, err := service.Enrich(t.Context(), &api.Session{ID: "child", ParentSessionID: "parent"}, tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: task.ID}})
				if err == nil || out.Source.WorkerBranchRoot != "" || out.Source.SourceWorkspaceKind == api.SourceWorkspaceKindProject {
					t.Fatalf("enriched damaged job: %+v %v", out.Source, err)
				}
				if _, err := q.Branches.prepareCompletion(t.Context(), task, true); err == nil {
					t.Fatal("completed with invalid scope")
				}
			case "report":
				result := hostCancellationResult(t.Context(), *task, "", ChangeReportDeps{})
				requireUnknownRound(t, result.ChangeReport)
			case "retention":
				kept := q.Branches.keepChanges(t.Context(), task, true)
				if !kept.held || kept.unsaved == nil || kept.changes.observed || kept.changes.Err == nil {
					t.Fatalf("retention: %+v", kept)
				}
				if got := q.Branches.inspectRound(t.Context(), task, true); got.observed || got.Err == nil {
					t.Fatalf("inspection: %+v", got)
				}
			default:
				if path == "cancel without inspection" && !f.recovery.ReleaseSpaceReserve() {
					t.Fatal("could not release the cancellation reserve")
				}
				edited := filepath.Join(task.WorkspaceRoot, "main.go")
				if path == "cancel with edits" {
					testutil.FailErr(t, "edit before cancellation", os.WriteFile(edited, []byte("package changed\n"), 0600))
				}
				result := api.WorkerResult{Status: "canceled", ChangeReport: &api.WorkerChangeReport{ChangedPaths: []string{"previous.go"}, ReceiptCount: 3, SettledCheckIds: []string{"previous"}}}
				testutil.FailErr(t, "cancel unreadable job", q.Cancel(t.Context(), task.ID, &result))
				stopped, ok := q.reads.Get(task.ID)
				if !ok || stopped.Status != api.WorkerStatusCanceled || stopped.Result == nil || stopped.WorkspaceRoot != task.WorkspaceRoot {
					t.Fatalf("lost canceled binding: %+v", stopped)
				}
				for _, report := range []*api.WorkerChangeReport{result.ChangeReport, stopped.Result.ChangeReport} {
					requireUnknownRound(t, report)
					if report.ReceiptCount != 3 {
						t.Errorf("receipt count: %d", report.ReceiptCount)
					}
				}
				released, err := branchDisposal{store: q.store, workspaces: f.manager}.releaseBranch(t.Context(), task.ID, true)
				if path != "cancel with edits" {
					if err != nil || !released {
						t.Fatalf("clean aborted job: %v %v", released, err)
					}
					if _, err := os.Stat(task.WorkspaceRoot); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("clean folder remained: %v", err)
					}
					return
				}
				if released || err == nil {
					t.Fatalf("release edited job: %v %v", released, err)
				}
				data, err := os.ReadFile(edited)
				if string(data) != "package changed\n" {
					t.Fatalf("edited file: %q %v", data, err)
				}
				testutil.FailErr(t, "retained workspace", err)
			}
		})
	}
}

func requireUnknownRound(t *testing.T, report *api.WorkerChangeReport) {
	t.Helper()
	if report == nil || !report.WorkspaceDirty || len(report.ChangedPaths) != 0 || report.Changed != nil || len(report.SettledCheckIds) != 0 || report.SourceRevision != "" {
		t.Fatalf("unexpected evidence for unreadable round: %+v", report)
	}
}

func TestDamagedScopeRefusesWorkAndAllowsCancellation(t *testing.T) {
	for _, raw := range []string{`[]`, `{"mode":"typo"}`} {
		t.Run(raw, func(t *testing.T) {
			f := newLayeredWorkerFixture(t, nil)
			q := f.queue
			ctx := t.Context()
			enqueue := func(mode api.TaskScopeMode) (string, error) {
				return q.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.source, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: mode}, AgentType: "implementer", Prompt: "work", Brief: "work"})
			}
			if _, err := enqueue("typo"); !errors.Is(err, workerrecords.ErrInvalidScope) {
				t.Fatalf("unknown scope admitted: %v", err)
			}
			bad := api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer", Prompt: "work", Brief: "work", Scope: &api.TaskScope{Mode: "typo"}}
			_, err := q.EnqueueWithTx(ctx, bad.ProjectID, bad, func(ctx context.Context, prepared api.WorkerTask, hooks TxJobHooks) (string, error) {
				tx, err := q.store.db.BeginTx(ctx, nil)
				if err != nil {
					return "", err
				}
				defer func() { _ = tx.Rollback() }()
				return prepared.ID, hooks.Insert(ctx, tx)
			})
			if !errors.Is(err, workerrecords.ErrInvalidScope) {
				t.Fatalf("atomic insert accepted invalid scope: %v", err)
			}
			id, err := enqueue(api.TaskScopeModeWrite)
			testutil.FailErr(t, "enqueue producer", err)
			_, err = q.store.db.ExecContext(ctx, `UPDATE worker_jobs SET scope_json=? WHERE id=?`, raw, id)
			testutil.FailErr(t, "damage pending scope", err)
			claim := func() (*api.WorkerTask, error) {
				return q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			}
			if _, err := claim(); !errors.Is(err, workerrecords.ErrInvalidScope) {
				t.Fatalf("claim damaged scope: %v", err)
			}
			task, ok, err := q.store.readTask(ctx, id)
			if err != nil || !ok || task.Status != api.WorkerStatusPending || task.WorkspaceRoot != "" {
				t.Fatalf("claim did not roll back: %+v %v", task, err)
			}
			if kept := q.Branches.keepChanges(ctx, task, false); kept.any() || kept.unsaved != nil {
				t.Fatalf("retained a nonexistent folder: %+v", kept)
			}
			if inspect, err := needsRoundInspection(task); inspect || err != nil {
				t.Fatalf("unbound inspection: %v %v", inspect, err)
			}
			var result api.WorkerResult
			testutil.FailErr(t, "cancel unbound job", q.Cancel(ctx, id, &result))
			if result.ChangeReport != nil && result.ChangeReport.WorkspaceDirty {
				t.Fatalf("unbound cancellation: %+v", result)
			}
		})
	}
}

func TestDamagedPrerequisiteBlocksOnlyItsConsumer(t *testing.T) {
	for _, damage := range []struct{ name, scope, result, merge string }{
		{"scope shape", `[]`, `{"status":"complete"}`, ""},
		{"scope mode", `{"mode":"typo"}`, `{"status":"complete"}`, ""},
		{"merge", `{"mode":"read"}`, `{"status":"complete"}`, "typo"},
		{"result", `{"mode":"read"}`, `{"status":"complete","summary":[]}`, ""},
	} {
		t.Run(damage.name, func(t *testing.T) {
			f := newLayeredWorkerFixture(t, nil)
			q := f.queue
			ctx := t.Context()
			enqueue := func(mode api.TaskScopeMode) (string, error) {
				return q.Enqueue(ctx, api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.source, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: mode}, AgentType: "implementer", Prompt: "work", Brief: "work"})
			}
			claim := func() (*api.WorkerTask, error) {
				return q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			}

			id, err := enqueue(api.TaskScopeModeRead)
			testutil.FailErr(t, "enqueue producer", err)
			_, err = q.store.db.ExecContext(ctx, `UPDATE worker_jobs SET status='complete',scope_json=?,result_json=?,merge_status=? WHERE id=?`, damage.scope, damage.result, damage.merge, id)
			testutil.FailErr(t, "seed completed producer", err)
			upstream, ok, err := q.store.readTask(ctx, id)
			if damage.merge != "" {
				if err == nil || upstream != nil {
					t.Fatalf("invalid merge published: %+v %v", upstream, err)
				}
			} else {
				if err != nil || !ok || api.WorkerOutputReady(upstream) || upstream.WorkspaceKind != api.WorkerWorkspaceKindUnreadable {
					t.Fatalf("damaged prerequisite ready: %+v %v", upstream, err)
				}
			}
			consumer, err := enqueue(api.TaskScopeModeRead)
			testutil.FailErr(t, "enqueue dependent", err)
			_, err = q.store.db.ExecContext(ctx, `INSERT INTO worker_prerequisites(worker_job_id,prerequisite_id) VALUES(?,?)`, consumer, id)
			testutil.FailErr(t, "bind prerequisite", err)
			if waiting, ok, err := q.store.readTask(ctx, consumer); err != nil || !ok || waiting.Failure == nil || waiting.Failure.Message == "" || len(waiting.Dependencies) != 1 || waiting.Dependencies[0].State != api.WorkerDependencyStateUnreadable {
				t.Fatalf("missing dependency refusal: %+v %v", waiting, err)
			}
			if _, err := claim(); !errors.Is(err, jobstate.ErrUnreadableAssignment) {
				t.Fatalf("claim bypassed dependency: %v", err)
			}
			other, err := enqueue("")
			testutil.FailErr(t, "enqueue unrelated reader", err)
			got, err := claim()
			if err != nil || got == nil || got.ID != other || got.EffectiveScope().Mode != api.TaskScopeModeRead {
				t.Fatalf("independent reader: %+v %v", got, err)
			}
		})
	}
}

type brokenBinding struct {
	earlierFormatBranches
	problem string
	root    string
}

func (b *brokenBinding) CreateWorkerBranch(ctx context.Context, roots []projectroot.RootRef, active, job string) (*workspace.Binding, workspace.SandboxLayout, error) {
	binding, layout, err := b.earlierFormatBranches.CreateWorkerBranch(ctx, roots, active, job)
	if err != nil {
		return nil, layout, err
	}
	b.root = binding.Root
	dir := enginepaths.MetaDirForBranchRoot(b.root)
	record := filepath.Join(dir, enginepaths.WorkerRecord.Name())
	switch b.problem {
	case "missing":
		err = os.Remove(record)
	case "damaged":
		err = os.WriteFile(record, []byte("{"), 0600)
	case "unfinished":
		err = workspace.WriteJobMeta(dir, workspace.JobMeta{Roots: []workspace.JobMetaRoot{{ID: roots[0].ID, Label: roots[0].Label, Path: roots[0].Path, IsPrimary: true}}})
	case "manifest directory":
		err = os.Mkdir(enginepaths.StatManifestForBranchRoot(b.root), 0700)
	}
	return binding, layout, err
}

func TestClaimRefusesUnprovenFolderFormat(t *testing.T) {
	for _, problem := range []string{"missing", "damaged", "unfinished", "manifest directory"} {
		t.Run(problem, func(t *testing.T) {
			f := layeredWorkerAt(t, nil, t.TempDir(), workspace.Filesystem{})
			b := &brokenBinding{earlierFormatBranches: earlierFormatBranches{f.manager}, problem: problem}
			q := f.queue
			q.Branches.SetWorkerWorkspaceManager(b)
			ctx := t.Context()
			id, err := f.queue.Enqueue(t.Context(), api.WorkerTask{ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.source, WorkspaceRootID: "root-id",
				Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"main.go"}},
				AgentType: "implementer", Prompt: "Update main.go", Brief: "Update main.go",
			})
			testutil.FailErr(t, "Enqueue", err)
			_, err = f.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "ClaimNext", err)

			if _, err = q.Branches.ClaimWorkerBranch(ctx, id); !errors.Is(err, ErrWorkerBranchClaimFailed) || b.root == "" {
				t.Fatalf("claim with %s: root=%q err=%v", problem, b.root, err)
			}
			store := q.Branches.store
			if won, err := store.SetWorkerWorkspace(ctx, id, b.root, ""); won || err == nil {
				t.Fatalf("bound without proof: won=%v err=%v", won, err)
			}
			row, ok, err := store.readTask(ctx, id)
			if err != nil || !ok || row.WorkspaceRoot != "" || row.WorkspaceBaselinePath != "" {
				t.Fatalf("unexpected workspace binding: task=%+v found=%v err=%v", row, ok, err)
			}
			assertFileHolds(t, filepath.Join(b.root, "main.go"), "package main\n")
		})
	}
}

// Inspect the live projection after the manager has reported progress but
// before the lane can commit its preparation.
type observedLaneCreation struct {
	workerlane.Workspaces
	created func() error
}

func (o observedLaneCreation) CreateWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, viewID string) (*workspace.Binding, workspace.SandboxLayout, error) {
	binding, layout, err := o.Workspaces.CreateWorkerBranch(ctx, roots, activeRootID, viewID)
	if err == nil {
		err = o.created()
	}
	return binding, layout, err
}

func TestRosterShowsOnlyTheLiveLanePreparation(t *testing.T) {
	for _, name := range []string{"finished", "failed"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			var check func(api.WorkerRosterWorkspaceState)
			observed := false
			var failure error
			if name == "failed" {
				failure = errors.New("cannot finish lane creation")
			}
			lane := newAdmittedLane(t, func() error {
				observed = true
				check(api.WorkerRosterWorkspaceStatePreparing)
				return failure
			})
			q := lane.queue
			source := func(queue *SQLQueue) workerroster.Source {
				return workerroster.Source{
					Reader:      workerops.NewReader(lane.records, queue.reads, nil, nil, nil),
					Preparation: queue.Branches.WorkspacePreparation,
					Shown:       workerroster.NewShownQuestions(),
				}
			}
			roster := source(q)
			task, err := q.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim first round", err)
			if task == nil || task.ID != "job-1" {
				t.Fatalf("first round task = %+v", task)
			}
			check = func(want api.WorkerRosterWorkspaceState) {
				t.Helper()
				job, found := q.reads.Get(task.ID)
				if !found || (job.WorkspacePreparation != nil) != (want == api.WorkerRosterWorkspaceStatePreparing) {
					t.Fatalf("job = %+v, want workspace %s", job, want)
				}
				if progress := job.WorkspacePreparation; progress != nil {
					progress.Stage = "changed by reader"
					list, err := q.reads.ListBySession(ctx, testdbseed.DefaultProjectID, "coord")
					testutil.FailErr(t, "list jobs", err)
					if len(list) != 1 || list[0].WorkspacePreparation == nil || list[0].WorkspacePreparation.Stage == progress.Stage {
						t.Fatalf("preparation was shared with a reader: %+v", list)
					}
					reopened := source(NewSQLServices(q.store.db, 4).Queue)
					stored, err := reopened.Board(ctx, "coord")
					testutil.FailErr(t, "read stored board", err)
					if len(stored) != 1 || stored[0].WorkspaceState == api.WorkerRosterWorkspaceStatePreparing {
						t.Fatalf("stored worker retained live progress: %+v", stored)
					}
				}
				board, err := roster.Board(ctx, "coord")
				testutil.FailErr(t, "read board", err)
				rows, _, err := roster.Template(ctx, "coord")
				testutil.FailErr(t, "read roster", err)
				if len(board) != 1 || board[0].LatestJobID != task.ID || board[0].WorkspaceState != want ||
					len(rows) != 1 || rows[0]["workspace_state"] != string(want) {
					t.Errorf("board = %+v, roster = %+v, want workspace %s", board, rows, want)
				}
			}
			_, err = q.Branches.ClaimWorkerBranch(ctx, task.ID)
			if !observed || !errors.Is(err, failure) {
				t.Fatalf("observed preparation = %v, claim error = %v, want %v", observed, err, failure)
			}
			check(api.WorkerRosterWorkspaceStateRetained)
		})
	}
}
