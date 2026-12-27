package worker_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTaskToolWorkflowWorkSuppliesOmittedFields(t *testing.T) {
	var enqueued api.WorkerTask
	var boundWorkID string
	dir := t.TempDir()
	sqlDB := taskStore(t, dir)
	testdbseed.InsertWorkflowRun(t, sqlDB, "run-1", "parent-1", testdbseed.DefaultProjectID)
	reg := taskTool(t, sqlDB, capture(&enqueued), worker.TaskToolDeps{
		WorkflowWork: func(_ context.Context, _ string, workID string) (spawn.WorkflowWork, bool, error) {
			if workID != "leg-2" {
				return spawn.WorkflowWork{}, false, nil
			}
			return spawn.WorkflowWork{
				RunID: "run-1", Phase: "execute", AgentType: "repo-researcher",
				Scope: &api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"internal/**"}},
			}, true, nil
		},
		BindWorkflowTask: func(_ context.Context, _ tools.ToolContext, workID string, _ *api.WorkerTask) error {
			boundWorkID = workID
			return nil
		},
	})
	_, err := reg.Run(t.Context(), "task", map[string]any{
		"brief": taskBrief("trace the subsystem"), "workflow_work_id": "leg-2",
	}, toolContext("parent-1", dir))
	testutil.FailErr(t, "dispatch a planned leg by id", err)
	if enqueued.AgentType != "repo-researcher" || boundWorkID != "leg-2" {
		t.Fatalf("task = %+v bound=%q want the leg's agent", enqueued, boundWorkID)
	}
	if paths := enqueued.EffectiveScope().Paths; len(paths) != 1 || paths[0] != "internal/**" {
		t.Fatalf("scope paths = %v want the leg's", paths)
	}
}

// taskStore is a store whose project has root r1 at dir and holds the
// given coordinator sessions.
func taskStore(t *testing.T, dir string, sessions ...string) *db.Store {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "task.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "r1", dir)
	for _, id := range sessions {
		testdbseed.InsertSession(t, sqlDB, id, testdbseed.DefaultProjectID)
	}
	return sqlDB
}

// taskTool registers the task tool over sqlDB's queue and worker records;
// wrap observes the queue.
func taskTool(t *testing.T, sqlDB *db.Store, wrap func(worker.WorkerQueue) worker.WorkerQueue, deps worker.TaskToolDeps) *tools.DefaultRegistry {
	t.Helper()
	services := worker.NewSQLServices(sqlDB, 4)
	var queue worker.WorkerQueue = services.Queue
	if wrap != nil {
		queue = wrap(queue)
	}
	deps.Queue, deps.WorkerRecords = queue, workerrecords.New(sqlDB)
	deps.Reviews = &workerops.Service{Reader: workerops.Reader{Records: deps.WorkerRecords, Jobs: services.Tasks}}
	if deps.Agents == nil {
		deps.Agents = orchestrationtest.Registry(t)
	}
	deps.Workers = worker.DefaultWorkersConfig()
	if deps.Plan == nil {
		deps.Plan = plantest.New(t, plantest.Deps(deps.WorkerRecords))
	}
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register task tool", worker.RegisterTaskTool(reg, deps))
	return reg
}

func capture(out *api.WorkerTask) func(worker.WorkerQueue) worker.WorkerQueue {
	return func(q worker.WorkerQueue) worker.WorkerQueue { return &captureQueue{WorkerQueue: q, out: out} }
}

func taskBrief(goal string) map[string]any {
	return map[string]any{"goal": goal, "done_when": []any{"Return grounded results."}}
}

type captureQueue struct {
	worker.WorkerQueue
	out *api.WorkerTask
}

func (c *captureQueue) EnqueueWithTx(
	ctx context.Context,
	projectID string,
	task api.WorkerTask,
	write func(ctx context.Context, prepared api.WorkerTask, insert func(ctx context.Context, tx *sql.Tx) error) (string, error),
) (string, error) {
	*c.out = task
	return c.WorkerQueue.EnqueueWithTx(ctx, projectID, task, write)
}

func TestTaskToolDraftScratchSpawnsImplementerWithWorkspacePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var enqueued api.WorkerTask
	ctx := context.Background()
	sqlDB := testdbfixture.Open(t, "task.db")
	projReg := project.NewSQLRegistry(sqlDB)
	p, err := projReg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "projReg.Create failed", err)
	scratch := project.PrimaryRootPath(p)
	roots := project.RootRefsFrom(p)
	if len(roots) != 1 {
		t.Fatalf("len(roots) = %d want 1", len(roots))
	}
	testdbseed.InsertSession(t, sqlDB, "parent-draft", p.ID)
	reg := taskTool(t, sqlDB, capture(&enqueued), worker.TaskToolDeps{})
	exec := toolexecution.NewExecutor(nil, reg, "coordinator")
	_, err = exec.Invoke(ctx, "task", map[string]any{
		"agent_type": "implementer",
		"brief":      taskBrief("ship core module"),
		"scope":      map[string]any{"mode": "write", "paths": []any{"src"}},
	}, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "parent-draft",
		ProjectID: p.ID, ToolCallID: "call-draft"}, Source: tools.InvocationSource{Roots: roots,
		ActiveRootID: roots[0].ID},
	})
	testutil.FailErr(t, "task implementer on draft scratch", err)
	if enqueued.WorkspacePath != scratch {
		t.Fatalf("workspace_path = %q want %q", enqueued.WorkspacePath, scratch)
	}
	if enqueued.AgentType != "implementer" {
		t.Fatalf("agent_type = %q want implementer", enqueued.AgentType)
	}
}

func TestTaskToolFreshDispatchRequiresAgentType(t *testing.T) {
	dir := t.TempDir()
	reg := taskTool(t, taskStore(t, dir, "p"), nil, worker.TaskToolDeps{})
	_, err := reg.Run(t.Context(), "task", map[string]any{
		"brief": taskBrief("new work"),
	}, toolContext("p", dir))
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.ToolArgsInvalid {
		t.Fatalf("err = %v want TOOL_ARGS_INVALID", err)
	}
	reason, _ := reject.Data["reason"].(string)
	if !strings.Contains(reason, "agent_type") {
		t.Fatalf("reason = %q want agent_type", reason)
	}
}

func TestTaskToolCapsAggregateBriefText(t *testing.T) {
	dir := t.TempDir()
	reg := taskTool(t, taskStore(t, dir, "parent-1"), nil, worker.TaskToolDeps{})
	exec := toolexecution.NewExecutor(nil, reg, "coordinator")
	_, err := exec.Invoke(context.Background(), "task", map[string]any{
		"agent_type": "implementer",
		"brief": map[string]any{
			"goal":      strings.Repeat("x", spawn.MaxTaskCharterRunes),
			"done_when": []any{"done"},
		},
	}, toolContext("parent-1", dir))
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.ToolArgsInvalid || reject.Data["max_runes"] != spawn.MaxTaskCharterRunes {
		t.Fatalf("err = %v want aggregate brief cap reject", err)
	}
}

var toolCalls atomic.Int64

// toolContext is one coordinator tool call in a project rooted at dir.
func toolContext(sessionID, dir string) tools.ToolContext {
	roots := []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}
	call := "call-" + strconv.FormatInt(toolCalls.Add(1), 10)
	return tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: call}, Source: tools.InvocationSource{Roots: roots, ActiveRootID: "r1"}}
}

func TestTaskToolDispatchWriteScopeInsideLinkedWorktree(t *testing.T) {
	root := t.TempDir()
	wt := filepath.Join(root, "worktree")
	testutil.FailErr(t, "mkdir worktree/pkg", os.MkdirAll(filepath.Join(wt, "pkg"), 0o755))
	testutil.FailErr(t, "write worktree .git", os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: /real/repo/.git/worktrees/wt\n"), 0o644))
	testutil.FailErr(t, "write worktree file", os.WriteFile(filepath.Join(wt, "pkg", "a.go"), []byte("package pkg\n"), 0o644))

	var enqueued api.WorkerTask
	reg := taskTool(t, taskStore(t, root, "parent-wt"), capture(&enqueued), worker.TaskToolDeps{})

	rawReceipt, err := reg.Run(t.Context(), "task", map[string]any{
		"agent_type": "implementer",
		"brief":      taskBrief("update pkg/a.go in linked worktree"),
		"scope":      map[string]any{"mode": "write", "paths": []any{"worktree/pkg/a.go"}},
	}, toolContext("parent-wt", root))
	testutil.FailErr(t, "dispatch write leg in linked worktree", err)

	checkScope := func(mode api.TaskScopeMode) {
		t.Helper()
		if scope := enqueued.EffectiveScope(); scope.Mode != mode || !slices.Equal(scope.Paths, []string{"worktree/pkg/a.go"}) {
			t.Fatalf("queued scope=%+v, want %s for the linked file", scope, mode)
		}
	}
	checkScope(api.TaskScopeModeWrite)

	var receipt map[string]any
	testutil.FailErr(t, "decode dispatch receipt", json.Unmarshal([]byte(rawReceipt), &receipt))
	if receipt["linked_checkout"] != true || receipt["vcs_access"] != false {
		t.Fatalf("expected dispatch receipt to report linked_checkout=true and vcs_access=false, got: %#v", receipt)
	}
	note, _ := receipt["vcs_note"].(string)
	if strings.TrimSpace(note) == "" || receipt["workspace_kind"] != "private_snapshot" {
		t.Fatalf("expected dispatch receipt vcs_note, got: %#v", receipt)
	}

	// Read-scoped leg in the same linked worktree does not set the write-isolation fact.
	rawReadReceipt, err := reg.Run(t.Context(), "task", map[string]any{
		"agent_type": "repo-researcher",
		"brief":      taskBrief("inspect git history in linked worktree"),
		"scope":      map[string]any{"mode": "read", "paths": []any{"worktree/pkg/a.go"}},
	}, toolContext("parent-wt", root))
	testutil.FailErr(t, "dispatch read leg in linked worktree", err)
	checkScope(api.TaskScopeModeRead)
	var readReceipt map[string]any
	testutil.FailErr(t, "decode read dispatch receipt", json.Unmarshal([]byte(rawReadReceipt), &readReceipt))
	if readReceipt["workspace_kind"] != "primary" {
		t.Fatalf("unexpected read workspace: %v", readReceipt)
	}
	for _, key := range []string{"linked_checkout", "vcs_access", "vcs_note"} {
		if _, has := readReceipt[key]; has {
			t.Fatalf("read receipt includes write restriction %s: %v", key, readReceipt)
		}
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
			raw, err := taskEnqueueOutput(tools.ToolContext{}, scope, tc.task, "worker-1")
			testutil.FailErr(t, "taskEnqueueOutput", err)
			var receipt map[string]any
			testutil.FailErr(t, "unmarshal receipt", json.Unmarshal([]byte(raw), &receipt))
			if receipt["workspace_kind"] != tc.want {
				t.Fatalf("workspace_kind = %v, want %q", receipt["workspace_kind"], tc.want)
			}
		})
	}
}

// TestTaskStartBrokenOffAtEveryStepLeavesNameUsableAndKeepsPlannedWorker verifies
// that a real task call with a name leaves no orphan worker occupying its name
// when interrupted before worker_jobs insert, before worker_rounds insert, or
// before ReleaseAdmitted, and that a worker planned beforehand stays intact.
func TestTaskStartBrokenOffAtEveryStepLeavesNameUsableAndKeepsPlannedWorker(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sqlDB := taskStore(t, dir, "parent-1")
	records := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "parent-1", Role: workerrecords.RoleCoordinator, PrincipalID: "parent-1"}

	planned, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "plan-1"}, workerrecords.WorkerSpec{
		Name:      "planned-one",
		AgentType: "repo-researcher",
		ScopeMode: workerrecords.ScopeRead,
		Charter:   api.WorkerTaskCharter{Goal: "planned work", DoneWhen: []string{"done"}},
	})
	testutil.FailErr(t, "create planned worker", err)

	var sqlQueue *worker.SQLQueue
	reg := taskTool(t, sqlDB, func(q worker.WorkerQueue) worker.WorkerQueue {
		sqlQueue = q.(*worker.SQLQueue)
		return q
	}, worker.TaskToolDeps{})

	execSQL := func(stmt string) {
		t.Helper()
		_, err := sqlDB.ExecContext(ctx, stmt)
		testutil.FailErr(t, stmt, err)
	}
	assertPlannedStillThere := func(stage string) {
		t.Helper()
		got, err := records.Worker(ctx, coord, planned.WorkerID)
		testutil.FailErr(t, "planned worker after "+stage, err)
		if got.Name != "planned-one" {
			t.Fatalf("planned worker after %s = %q, want planned-one", stage, got.Name)
		}
	}
	callTask := func(callID, name string) (string, error) {
		tctx := toolContext("parent-1", dir)
		tctx.Identity.ToolCallID = callID
		args := map[string]any{
			"name":       name,
			"agent_type": "repo-researcher",
			"brief":      taskBrief("inspect " + name),
			"scope":      map[string]any{"mode": "read"},
		}
		return reg.Run(ctx, "task", args, tctx)
	}

	// Step 1: break off before worker_jobs insert (simulating process death so
	// no in-process Discard cleanup can run).
	execSQL(`CREATE TEMP TRIGGER block_worker_delete BEFORE DELETE ON workers BEGIN SELECT RAISE(ABORT, 'process died before discard'); END;`)
	execSQL(`CREATE TEMP TRIGGER crash_before_job BEFORE INSERT ON worker_jobs BEGIN SELECT RAISE(ABORT, 'crash before job'); END;`)
	if _, err := callTask("call-before-job-1", "alpha"); err == nil {
		t.Fatal("task call succeeded despite crash_before_job trigger")
	}
	execSQL(`DROP TRIGGER crash_before_job;`)
	execSQL(`DROP TRIGGER block_worker_delete;`)
	testutil.FailErr(t, "restart settle after crash_before_job", sqlQueue.SettleLeftHeldJobs(ctx))
	if _, err := callTask("call-before-job-2", "alpha"); err != nil {
		t.Fatalf("reusing name alpha after crash before job failed: %v", err)
	}
	assertPlannedStillThere("crash_before_job")

	// Step 2: break off after worker_jobs insert, before worker_rounds insert
	// (simulating process death between job and round so Discard never runs).
	execSQL(`CREATE TEMP TRIGGER block_worker_delete BEFORE DELETE ON workers BEGIN SELECT RAISE(ABORT, 'process died before discard'); END;`)
	execSQL(`CREATE TEMP TRIGGER crash_before_round BEFORE INSERT ON worker_rounds BEGIN SELECT RAISE(ABORT, 'crash before round'); END;`)
	if _, err := callTask("call-before-round-1", "beta"); err == nil {
		t.Fatal("task call succeeded despite crash_before_round trigger")
	}
	execSQL(`DROP TRIGGER crash_before_round;`)
	execSQL(`DROP TRIGGER block_worker_delete;`)
	testutil.FailErr(t, "restart settle after crash_before_round", sqlQueue.SettleLeftHeldJobs(ctx))
	if _, err := callTask("call-before-round-2", "beta"); err != nil {
		t.Fatalf("reusing name beta after crash before round failed: %v", err)
	}
	assertPlannedStillThere("crash_before_round")

	// Step 3: break off after worker + held job + round are committed, before
	// ReleaseAdmitted flips the job from held to pending (blocking any update
	// to worker_jobs to simulate process death). Restart releases it to pending.
	execSQL(`CREATE TEMP TRIGGER crash_before_release BEFORE UPDATE ON worker_jobs BEGIN SELECT RAISE(ABORT, 'process died before release'); END;`)
	if _, err := callTask("call-before-release-1", "gamma"); err == nil {
		t.Fatal("task call succeeded despite crash_before_release trigger")
	}
	execSQL(`DROP TRIGGER crash_before_release;`)
	testutil.FailErr(t, "restart settle after crash_before_release", sqlQueue.SettleLeftHeldJobs(ctx))

	gammaWorker, err := records.Resolve(ctx, coord, "gamma")
	testutil.FailErr(t, "gamma worker after restart", err)
	rounds, err := records.Rounds(ctx, coord, gammaWorker.ID)
	testutil.FailErr(t, "gamma rounds after restart", err)
	if len(rounds) != 1 {
		t.Fatalf("gamma rounds = %d, want 1", len(rounds))
	}
	job, ok := worker.NewSQLServices(sqlDB, 4).Tasks.Get(rounds[0].JobID)
	if !ok {
		t.Fatalf("gamma job %s not found after restart", rounds[0].JobID)
	}
	if job.Status != api.WorkerStatusPending {
		t.Fatalf("gamma job status after restart = %s, want pending", job.Status)
	}
	if _, err := callTask("call-before-release-2", "gamma"); err == nil {
		t.Fatal("fresh task call with gamma name succeeded despite committed pending worker")
	} else if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.TaskWorkerNameTaken {
		t.Fatalf("fresh task call with gamma name = %v (%+v), want TASK_WORKER_NAME_TAKEN", err, reject)
	}
	assertPlannedStillThere("crash_before_release")

	// Sanity: a fresh named task after all three crashes returns valid JSON naming its worker.
	raw, err := callTask("call-clean-delta", "delta")
	testutil.FailErr(t, "clean delta task", err)
	var out map[string]any
	testutil.FailErr(t, "decode task output", json.Unmarshal([]byte(raw), &out))
	if out["worker"] != "delta" {
		t.Fatalf("delta output worker = %v, want delta", out["worker"])
	}
}

// TestEnqueueWithTxPropagatesReceiptLookupErrors verifies that a failed
// idempotent receipt lookup stops before running write, and a failed
// post-insert lookup joins both errors instead of hiding either.
func TestEnqueueWithTxPropagatesReceiptLookupErrors(t *testing.T) {
	ctx := t.Context()

	t.Run("pre-insert lookup error skips write", func(t *testing.T) {
		sqlDB := taskStore(t, t.TempDir(), "parent-1")
		q := worker.NewSQLServices(sqlDB, 4).Queue
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()

		writeCalled := false
		_, err := q.EnqueueWithTx(canceledCtx, testdbseed.DefaultProjectID, api.WorkerTask{
			ParentSessionID: "parent-1",
			SourceCall: api.WorkerSourceCall{
				ID:         "call-pre-err",
				ArgsDigest: "digest-1",
			},
			AgentType: "repo-researcher",
			Brief:     "work",
			Prompt:    "work",
		}, func(context.Context, api.WorkerTask, func(context.Context, *sql.Tx) error) (string, error) {
			writeCalled = true
			return "job-never", nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("EnqueueWithTx error = %v, want context.Canceled", err)
		}
		if writeCalled {
			t.Fatal("write callback ran despite failed pre-insert receipt lookup")
		}
	})

	t.Run("post-insert lookup error joins insert and lookup errors", func(t *testing.T) {
		dir := t.TempDir()
		sqlDB := taskStore(t, dir, "parent-1")
		q := worker.NewSQLServices(sqlDB, 4).Queue
		callCtx, cancel := context.WithCancel(ctx)

		insertErr := errors.New("synthetic insert failure")
		_, err := q.EnqueueWithTx(callCtx, testdbseed.DefaultProjectID, api.WorkerTask{
			ParentSessionID: "parent-1",
			SourceCall: api.WorkerSourceCall{
				ID:         "call-post-err",
				ArgsDigest: "digest-2",
			},
			AgentType:     "repo-researcher",
			WorkspacePath: dir,
			Brief:         "work",
			Prompt:        "work",
		}, func(context.Context, api.WorkerTask, func(context.Context, *sql.Tx) error) (string, error) {
			cancel()
			return "", insertErr
		})
		if !errors.Is(err, insertErr) {
			t.Fatalf("EnqueueWithTx error = %v, want to wrap insertErr", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("EnqueueWithTx error = %v, want joined context.Canceled lookup error", err)
		}
	})
}
