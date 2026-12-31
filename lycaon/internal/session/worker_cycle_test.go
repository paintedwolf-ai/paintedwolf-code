package session_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestParentSessionWorkerCycleIdleWithoutQueue(t *testing.T) {
	idle, err := workeroutcomes.ParentSessionWorkerCycleIdle(t.Context(), nil, testdbseed.DefaultProjectID, "parent-without-workers", "")
	testutil.FailErr(t, "worker cycle without configured queue", err)
	if !idle {
		t.Fatal("a session without a worker queue must remain idle")
	}
}

func TestParentSessionWorkerCycleIdle(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "parent-1")
	dir := t.TempDir()
	parent := "parent-1"

	idle, err := workeroutcomes.ParentSessionWorkerCycleIdle(ctx, qReads, testdbseed.DefaultProjectID, parent, "")
	testutil.FailErr(t, "workeroutcomes.ParentSessionWorkerCycleIdle", err)
	if !idle {
		t.Fatal("expected idle with no jobs")
	}

	jobID, err := q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: parent,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "implementer",
		Prompt:    "work",
		Brief:     "fixture",
		Status:    api.WorkerStatusPending,
	})
	testutil.FailErr(t, "Enqueue", err)

	idle, err = workeroutcomes.ParentSessionWorkerCycleIdle(ctx, qReads, testdbseed.DefaultProjectID, parent, "")
	testutil.FailErr(t, "workeroutcomes.ParentSessionWorkerCycleIdle with pending", err)
	if idle {
		t.Fatal("expected not idle with pending job")
	}

	idle, err = workeroutcomes.ParentSessionWorkerCycleIdle(ctx, qReads, testdbseed.DefaultProjectID, parent, jobID)
	testutil.FailErr(t, "workeroutcomes.ParentSessionWorkerCycleIdle excluding non-terminal job", err)
	if idle {
		t.Fatal("expected not idle when excluding a non-terminal pending job")
	}

	task, err := q.ClaimNext(ctx, worker.ClaimRequest{ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "ClaimNext", err)
	completed, err := q.Complete(ctx, task, api.WorkerResult{Status: "complete"})
	testutil.FailErr(t, "Complete", err)
	if !completed {
		t.Fatal("expected completion to win its claim")
	}

	idle, err = workeroutcomes.ParentSessionWorkerCycleIdle(ctx, qReads, testdbseed.DefaultProjectID, parent, "")
	testutil.FailErr(t, "workeroutcomes.ParentSessionWorkerCycleIdle with pending terminal delivery", err)
	if idle {
		t.Fatal("expected not idle while terminal delivery is pending")
	}

	idle, err = workeroutcomes.ParentSessionWorkerCycleIdle(ctx, qReads, testdbseed.DefaultProjectID, parent, jobID)
	testutil.FailErr(t, "workeroutcomes.ParentSessionWorkerCycleIdle excluding publishing terminal job", err)
	if !idle {
		t.Fatal("expected idle when excluding the exact publishing terminal job")
	}
}

func TestParentSessionWorkerCycleWaitsForTerminalOutcomeDelivery(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 1, testdbseed.DefaultProjectID, "parent-outcome")
	parent := "parent-outcome"
	jobID, err := q.Enqueue(ctx, api.WorkerTask{
		AgentType:       "implementer",
		ParentSessionID: parent, ProjectID: testdbseed.DefaultProjectID,
		Prompt: "fixture", Brief: "fixture", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue", err)
	task, err := q.ClaimNext(ctx, worker.ClaimRequest{ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	completed, err := q.Complete(ctx, task, api.WorkerResult{Status: "complete"})
	testutil.FailErr(t, "complete", err)
	if !completed {
		t.Fatal("completion lost its claim")
	}
	idle, err := workeroutcomes.ParentSessionWorkerCycleIdle(ctx, qReads, testdbseed.DefaultProjectID, parent, "")
	testutil.FailErr(t, "idle before delivery", err)
	if idle {
		t.Fatal("terminal result became idle before its parent projection was delivered")
	}
	testutil.FailErr(t, "mark delivered", q.MarkOutcomeDelivered(ctx, jobID))
	idle, err = workeroutcomes.ParentSessionWorkerCycleIdle(ctx, qReads, testdbseed.DefaultProjectID, parent, "")
	testutil.FailErr(t, "idle after delivery", err)
	if !idle {
		t.Fatal("delivered terminal result still held the worker cycle")
	}
}

func TestObserveTaskDispatchParallelCap(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "parent-1")
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}

	deps := workeradmission.WorkerCycleGuardDeps{Workers: qReads}
	readScoutArgs := map[string]any{
		"agent_type": "path-explorer",
		"brief":      testTaskBrief("read scout"),
		"scope":      map[string]any{"mode": "read"},
	}
	cap := spawn.MaxInFlightTaskWorkers

	for i := 0; i < cap; i++ {
		agentType := fmt.Sprintf("agent-%d", i)
		_, err := q.Enqueue(ctx, api.WorkerTask{
			ParentSessionID: sess.ID,
			ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
			AgentType: agentType,
			Prompt:    "work",
			Brief:     "fixture",
			Status:    api.WorkerStatusPending,
		})
		testutil.FailErr(t, "Enqueue job", err)

		gc := oartest.ToolCallContext("task", nil)
		testutil.FailErr(t, "Observe after enqueue", workeradmission.ObserveTaskDispatch(ctx, deps, sess, resolveObservedTask(t, readScoutArgs), gc))
		blocked := evaluateHasCode(t, gc, policycode.CoordinatorWorkerInFlight.String())
		if i < cap-1 {
			if blocked || gc.Workers.WorkerSpawnBlocked {
				t.Fatalf("expected allow with %d in-flight jobs", i+1)
			}
			continue
		}
		if !blocked || !gc.Workers.WorkerSpawnBlocked {
			t.Fatalf("expected reject at cap with %d in-flight jobs", cap)
		}
	}
}

func TestObserveTaskDispatch(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "parent-1")
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfig", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	deps := workeradmission.WorkerCycleGuardDeps{
		Workers: qReads,
	}

	gc := oartest.ToolCallContext("task", nil)
	testutil.FailErr(t, "Observe empty", workeradmission.ObserveTaskDispatch(ctx, deps, sess, resolveObservedTask(t, map[string]any{
		"agent_type": "path-explorer",
		"brief":      testTaskBrief("scout"),
	}), gc))
	if evaluateHasCode(t, gc, policycode.CoordinatorWorkerInFlight.String()) {
		t.Fatal("expected allow with no in-flight jobs")
	}

	for i := 0; i < spawn.MaxInFlightTaskWorkers; i++ {
		_, err = q.Enqueue(ctx, api.WorkerTask{
			ParentSessionID: sess.ID,
			ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
			AgentType: "path-explorer",
			Prompt:    "work",
			Brief:     "fixture",
		})
		testutil.FailErr(t, "Enqueue", err)
	}

	gc = oartest.ToolCallContext("task", nil)
	testutil.FailErr(t, "Observe at cap", workeradmission.ObserveTaskDispatch(ctx, deps, sess, resolveObservedTask(t, map[string]any{
		"agent_type": "implementer",
		"brief":      testTaskBrief("write leg at cap"),
		"scope": map[string]any{
			"mode":  "write",
			"paths": []any{"internal/auth/**"},
		},
	}), gc))
	if !evaluateHasCode(t, gc, policycode.CoordinatorWorkerInFlight.String()) {
		t.Fatal("expected COORDINATOR_WORKER_IN_FLIGHT")
	}
	formatted, err := guidance.NewStaticRejectFormatter(cfg).Format(policycode.CoordinatorWorkerInFlight.String(), gc.RejectData[policycode.CoordinatorWorkerInFlight.String()])
	testutil.FailErr(t, "Format", err)
	if !strings.Contains(formatted, "Rejected:") {
		t.Fatalf("expected formatted reject block: %v", formatted)
	}
}

func TestObserveTaskDispatchAllowsUnderCap(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "parent-1")
	dir := t.TempDir()
	sess := &api.Session{
		ID:            "parent-1",
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: dir,
		Posture:       api.SessionPostureBuild,
		AgentType:     "coordinator",
	}
	deps := workeradmission.WorkerCycleGuardDeps{Workers: qReads}

	_, err := q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: sess.ID,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "implementer",
		Prompt:    "work",
		Brief:     "fixture",
	})
	testutil.FailErr(t, "Enqueue", err)

	gc := oartest.ToolCallContext("task", nil)
	testutil.FailErr(t, "Observe under cap", workeradmission.ObserveTaskDispatch(ctx, deps, sess, resolveObservedTask(t, map[string]any{
		"agent_type": "path-explorer",
	}), gc))
	if evaluateHasCode(t, gc, policycode.CoordinatorWorkerInFlight.String()) {
		t.Fatal("expected allow with one in-flight job under cap")
	}
}

func TestShouldNudgeCoordinatorLoopAfterWorkerTask(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "parent-1")
	dir := t.TempDir()
	parent := "parent-1"
	mgr := session.NewHost(storetest.New(t, testdbseed.DefaultProjectID), session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetWorkerQueue(qReads, q, q.Branches)

	if !mgr.Workers.State.ShouldNudge(ctx, parent, testdbseed.DefaultProjectID, "") {
		t.Fatal("expected true when worker cycle is idle")
	}

	jobID, err := q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: parent,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "implementer",
		Prompt:    "work",
		Brief:     "fixture",
	})
	testutil.FailErr(t, "Enqueue", err)

	if mgr.Workers.State.ShouldNudge(ctx, parent, testdbseed.DefaultProjectID, "") {
		t.Fatal("expected false while jobs pending without completing job id")
	}
	if !mgr.Workers.State.ShouldNudge(ctx, parent, testdbseed.DefaultProjectID, jobID) {
		t.Fatal("expected true when excluding completing job before queue.Complete")
	}
}

func TestShouldNudgeCoordinatorLoopAfterWorkerTaskWriteWakesWithSiblingPending(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "parent-1")
	dir := t.TempDir()
	parent := "parent-1"
	mgr := session.NewHost(storetest.New(t, testdbseed.DefaultProjectID), session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetWorkerQueue(qReads, q, q.Branches)

	writeA, err := q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: parent,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "implementer",
		Prompt:    "a",
		Brief:     "fixture",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"a.py"}},
	})
	testutil.FailErr(t, "Enqueue write A", err)
	_, err = q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: parent,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "implementer",
		Prompt:    "b",
		Brief:     "fixture",
		Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"b.py"}},
	})
	testutil.FailErr(t, "Enqueue write B", err)

	// I23 / D20: A completed write worker wakes the coordinator regardless of
	// sibling activity, while ParentSessionWorkerCycleIdle stays false.
	if !mgr.Workers.State.ShouldNudge(ctx, parent, testdbseed.DefaultProjectID, writeA) {
		t.Fatal("expected true for write worker wake even while sibling write is pending")
	}
	if idle, err := workeroutcomes.ParentSessionWorkerCycleIdle(ctx, qReads, testdbseed.DefaultProjectID, parent, writeA); err != nil || idle {
		t.Fatalf("ParentSessionWorkerCycleIdle = (%v, %v), want (false, nil)", idle, err)
	}
}

func TestShouldNudgeCoordinatorLoopAfterWorkerTaskPerJobWakeWhileSiblingsInFlight(t *testing.T) {
	ctx := context.Background()
	q, qReads := workertest.NewQueue(t, 8, testdbseed.DefaultProjectID, "parent-1")
	dir := t.TempDir()
	parent := "parent-1"
	mgr := session.NewHost(storetest.New(t, testdbseed.DefaultProjectID), session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetWorkerQueue(qReads, q, q.Branches)

	jobA, err := q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: parent,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "path-explorer",
		Prompt:    "a",
		Brief:     "fixture",
	})
	testutil.FailErr(t, "Enqueue A", err)
	_, err = q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: parent,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: "repo-researcher",
		Prompt:    "b",
		Brief:     "fixture",
	})
	testutil.FailErr(t, "Enqueue B", err)

	if !mgr.Workers.State.ShouldNudge(ctx, parent, testdbseed.DefaultProjectID, jobA) {
		t.Fatal("expected true for per-job wake while sibling job still pending")
	}
}

func TestBuildImplementSessionStateLedgerOverridesStaleEnvelope(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "Create parent", err)

	q, qReads := workertest.NewQueue(t, 4, testdbseed.DefaultProjectID, parent.ID)
	_, err = q.Enqueue(ctx, api.WorkerTask{
		ParentSessionID: parent.ID,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType:     "implementer",
		Prompt:        "done",
		Brief:         "fixture",
		Status:        api.WorkerStatusComplete,
		MergeStatus:   api.WorkerMergeStatusMerged,
		WorkerFolders: api.WorkerFolders{WorkspaceRoot: filepath.Join(dir, settingsoverlay.DirName(), "overlays", "job-merged")},
		Scope:         &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"a.go"}},
	})
	testutil.FailErr(t, "Enqueue merged worker", err)

	staleEnvelope := `<task job_id="job-stale" agent_type="implementer" state="complete" merge_status="pending"><summary>wrote</summary></task>`
	if err := store.Transcript.AppendMessages(ctx, parent.ID, api.Message{
		Role:    api.MessageRoleAssistant,
		Content: staleEnvelope,
	}); err != nil {
		testutil.FailErr(t, "AppendMessages", err)
	}

	mgr := session.NewHost(store, session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	state := mgr.Workers.State.ForSession(ctx, parent)
	if len(state.PendingOverlayIDs) != 0 {
		t.Fatalf("pending = %v want empty when ledger has no pending merges", state.PendingOverlayIDs)
	}

	profile := surface.ResolveTurnProfile(
		api.CoordinatorRunContext{},
		parent,
		[]api.Message{
			{Role: api.MessageRoleAssistant, Content: staleEnvelope},
			{Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal, Kind: api.MessageKindHostLoopWake},
		},
		state,
	)
	if profile.SurfaceID == surface.SurfaceImplementOverlayPromote {
		t.Fatalf("surface = %q want dispatch or synthesis when ledger overrides stale envelope", profile.SurfaceID)
	}
}

func TestWorktreeReach_workerInheritance(t *testing.T) {
	sessionStore := storetest.New(t)
	repoDir := t.TempDir()
	testutil.FailErr(t, "write README", os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644))
	gittest.InitCommit(t, repoDir, "init")
	if resolved, err := filepath.EvalSymlinks(repoDir); err == nil {
		repoDir = resolved
	}

	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}})
	mgr := session.NewHost(sessionStore, session.Models{Client: mock, Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	reg := project.NewSQLRegistry(sessionStore.DB())
	proj, err := projecttest.CreateWithRoot(t.Context(), reg, repoDir)
	testutil.FailErr(t, "CreateWithRoot", err)
	mgr.SetProjectRegistry(reg)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: proj.ID,
	}, proj.ID)
	testutil.FailErr(t, "create session", err)

	gm := git.NewManager()
	base, err := gm.Branch(t.Context(), repoDir)
	testutil.FailErr(t, "base branch", err)
	wtParent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval wt parent", err)
	wtPath := filepath.Join(wtParent, "wt-"+sess.ID)
	branch := "session/" + sess.ID
	testutil.FailErr(t, "AddWorktree", gm.AddWorktree(t.Context(), repoDir, wtPath, branch, base))
	testutil.FailErr(t, "PutWorktreeBinding", sessionStore.Sessions.PutWorktreeBinding(t.Context(), store.WorktreeBinding{
		SessionID:    sess.ID,
		ProjectID:    proj.ID,
		RepoID:       "r-test",
		Toplevel:     repoDir,
		WorktreePath: wtPath,
		Branch:       branch,
		BaseBranch:   base,
	}))

	marker := "worker-src-only.txt"
	testutil.FailErr(t, "wt-only file", os.WriteFile(filepath.Join(wtPath, marker), []byte("from-wt\n"), 0o644))

	tctx, err := mgr.ToolContext.Build(t.Context(), sess, "", inject.Machine{})
	testutil.FailErr(t, "buildToolContext", err)
	if filepath.Clean(tctx.Source.Roots[0].Path) != filepath.Clean(wtPath) {
		t.Fatalf("substituted root = %q want %q", tctx.Source.Roots[0].Path, wtPath)
	}
	child, err := sessionStore.Sessions.CreateChild(t.Context(), sess, api.SpawnChildRequest{AgentType: "implementer", Prompt: "edit"})
	testutil.FailErr(t, "CreateChild", err)
	childCtx, err := mgr.ToolContext.Build(t.Context(), child, "", inject.Machine{})
	testutil.FailErr(t, "build child ToolContext", err)
	if filepath.Clean(childCtx.Source.Roots[0].Path) != filepath.Clean(wtPath) {
		t.Fatalf("child root = %q want inherited worktree %q", childCtx.Source.Roots[0].Path, wtPath)
	}

	// Go through the real worker queue, branch claim, completion, and landing path.
	services := worker.NewSQLServices(sessionStore.DB(), 2)
	q := services.Queue
	dataDir := testbaseline.DataDir(t, sessionStore.DB())
	q.Branches.SetProjectStore(reg)
	q.Branches.SetBaselineStore(sourceledger.New(sessionStore.DB(), filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	ws := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	q.Branches.SetWorkerWorkspaceManager(ws)

	projScope := project.ScopeFromToolContext(tctx.Identity.ProjectID, tctx.Source.ActiveRootID, tctx.Source.Roots, tctx.ActiveRootPath())
	task := api.WorkerTask{
		ID:              "job-reach",
		ParentSessionID: sess.ID,
		ChildSessionID:  child.ID,
		AgentType:       "implementer",
		Prompt:          "edit",
		Brief:           "edit",
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite},
		ProjectID:       projScope.ProjectID,
		WorkspaceRootID: projScope.WorkspaceRootID,
		WorkspacePath:   projScope.WorkspacePath,
		ExecutionTarget: api.ExecutionTargetLocal,
	}
	testutil.FailErr(t, "ApplyEnqueueDefaults", worker.ApplyEnqueueDefaults(&task, projScope, worker.DefaultWorkersConfig()))
	_, err = q.Enqueue(t.Context(), task)
	testutil.FailErr(t, "Enqueue", err)

	claimed, err := q.ClaimNext(t.Context(), worker.ClaimRequest{
		ProjectID:       proj.ID,
		ClaimedBy:       "test",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "ClaimNext", err)
	branched, err := q.Branches.ClaimWorkerBranch(t.Context(), claimed.ID)
	testutil.FailErr(t, "ClaimWorkerBranch", err)
	branched.ClaimToken = claimed.ClaimToken

	data, err := os.ReadFile(filepath.Join(branched.WorkspaceRoot, marker))
	testutil.FailErr(t, "read worktree-only marker in worker branch", err)
	if string(data) != "from-wt\n" {
		t.Fatalf("overlay content = %q want from-wt", data)
	}
	testutil.FailErr(t, "write worker edit", os.WriteFile(filepath.Join(branched.WorkspaceRoot, "worker-landed.txt"), []byte("landed\n"), 0o644))
	won, err := q.Complete(t.Context(), branched, api.WorkerResult{Status: "complete"})
	testutil.FailErr(t, "Complete", err)
	if !won {
		t.Fatal("Complete did not win")
	}

	mergeSvc := &worker.MergeService{
		Queue:     services.Tasks,
		Branches:  q.Branches,
		Store:     services.Promotions,
		Workspace: ws,
		Projects:  reg,
		DataDir:   dataDir,
	}
	_, err = mergeSvc.PromoteOverlay(t.Context(), sess.ID, branched.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "PromoteOverlay", err)

	if _, err := os.Stat(filepath.Join(wtPath, "worker-landed.txt")); err != nil {
		t.Fatalf("worker edit did not land in chat worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "worker-landed.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worker edit must not land in project folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoDir, marker)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("marker must not exist in user folder")
	}
}
