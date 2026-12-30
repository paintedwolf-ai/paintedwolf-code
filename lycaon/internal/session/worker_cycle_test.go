package session_test

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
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
