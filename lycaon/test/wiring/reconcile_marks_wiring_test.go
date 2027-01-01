package wiring

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func deliverAutoCompletedWorkerOutcomes(t *testing.T, h *Harness, ctx context.Context, sessionID, runID string) {
	t.Helper()
	tasks, err := h.Workers.Tasks.ListByWorkflowRunID(ctx, runID)
	testutil.FailErr(t, "list workflow worker tasks", err)
	for i := range tasks {
		testutil.FailErr(t, "mark auto-completed worker outcome delivered", h.Workers.Queue.MarkOutcomeDelivered(ctx, tasks[i].ID))
		h.Sessions.Manager.Coordinator.Workers.Terminal(ctx, sessionID, tasks[i].ID)
	}
}

// requireOneTurnForPhaseAndResults checks that one turn showed the coordinator
// the phase it entered and every finished worker. Each of them asks for a turn;
// an ask that finds nothing left to show starts none.
func requireOneTurnForPhaseAndResults(t *testing.T, h *Harness, ctx context.Context, sessionID string) actionoutcome.WakeRecord {
	t.Helper()
	wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sessionID).Wakes.Snapshot()
	var turnID string
	testutil.FailErr(t, "read the session's only turn", h.Store.DB().QueryRowContext(ctx,
		`SELECT CASE count(*) WHEN 1 THEN max(id) ELSE '' END FROM turns WHERE session_id = ?`, sessionID).Scan(&turnID))
	if turnID == "" {
		t.Fatalf("the session did not have exactly one turn: %+v", wakes)
	}
	if owed, err := owedresults.Open(ctx, h.Store.DB(), sessionID); err != nil || len(owed) != 0 {
		t.Fatalf("results still owed after the turn: %+v, %v", owed, err)
	}
	entered := slices.DeleteFunc(wakes, func(wake actionoutcome.WakeRecord) bool { return wake.Anchor != string(anchor.PhaseAdvanced) })
	if len(entered) != 1 || entered[0].TurnID != turnID {
		t.Fatalf("phase entry wakes = %+v, want one shown in turn %s", entered, turnID)
	}
	return entered[0]
}

type enabledLoopLimits struct{ enabled atomic.Bool }

func (l *enabledLoopLimits) SessionLimits(string) settings.SessionLimits {
	limits := settings.DefaultSessionLimits()
	enabled := l.enabled.Load()
	limits.CoordinatorLoop = &enabled
	return limits
}

// TestBugbashHumanStartWakesCoordinatorAtExpand verifies that starting bugbash
// as a person runs hunt -> triage -> expand and wakes the coordinator once with
// expand's phase-entry prompt.
func TestBugbashHumanStartWakesCoordinatorAtExpand(t *testing.T) {
	h := BuildForTest(t, WithAutoCompleteLegs(), WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(true)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "bugbash-expand-wake")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
	testutil.FailErr(t, "create session", err)

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "bugbash", WorkflowVersion: activeWorkflowVersion(t, h, "bugbash"), Request: "Audit the project",
	})
	testutil.FailErr(t, "start bugbash", err)

	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "expand")
	deliverAutoCompletedWorkerOutcomes(t, h, ctx, sess.ID, run.ID)

	waitCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := h.Recording.AwaitRequest(waitCtx, 0)
	if err != nil {
		wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()
		t.Fatalf("await coordinator model request at expand: %v (wakes=%+v)", err, wakes)
	}
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	requireOneTurnForPhaseAndResults(t, h, ctx, sess.ID)
	if !req.Debug.HostTurn {
		t.Fatal("the turn at expand was not started by the host")
	}
	gotRun, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload bugbash run", err)
	if gotRun.CurrentPhase != "expand" {
		t.Fatalf("bugbash phase = %q, want expand", gotRun.CurrentPhase)
	}
}

// TestOptionsHumanStartWakesCoordinatorAtJudge verifies that starting options
// as a person runs fan_out and wakes the coordinator once at judge.
func TestOptionsHumanStartWakesCoordinatorAtJudge(t *testing.T) {
	h := BuildForTest(t, WithAutoCompleteLegs(), WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(true)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "options-judge-wake")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
	testutil.FailErr(t, "create session", err)

	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "options", WorkflowVersion: activeWorkflowVersion(t, h, "options"), Request: "Pick postgres or sqlite",
	})
	testutil.FailErr(t, "start options", err)

	WaitWorkflowPhase(t, ctx, h.Workflows.Manager, run.ID, "judge")
	deliverAutoCompletedWorkerOutcomes(t, h, ctx, sess.ID, run.ID)

	waitCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = h.Recording.AwaitRequest(waitCtx, 0)
	if err != nil {
		wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()
		t.Fatalf("await coordinator model request at judge: %v (wakes=%+v)", err, wakes)
	}
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	entry := requireOneTurnForPhaseAndResults(t, h, ctx, sess.ID)
	if entry.PhaseEntryPrompt == nil || entry.PhaseEntryPrompt.RunID != run.ID || entry.PhaseEntryPrompt.PhaseID != "judge" {
		t.Fatalf("options judge wake PhaseEntryPrompt = %+v, want run=%s phase=judge", entry.PhaseEntryPrompt, run.ID)
	}
}

// TestTopologyStartedInsideReconcileStartsPhaseChild verifies that when an
// advance inside ReconcileRun starts a topology, finishing that topology and
// entering a phase with a phase-entry child starts the child run.
func TestTopologyStartedInsideReconcileStartsPhaseChild(t *testing.T) {
	h := BuildForTest(t, WithAutoCompleteLegs(), WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)

	optionsVer := activeWorkflowVersion(t, h, "options")
	h.RegisterManifest(workflowdef.Manifest{
		ID:       "options",
		Version:  optionsVer,
		Name:     "Options Reconcile Child",
		Phases:   []string{"gate", "fan_out", "spawn_child", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "gate", ActivityLabel: "Gate", CompleteWhen: "gates_satisfied", Next: "fan_out"},
			{
				ID:                "fan_out",
				ActivityLabel:     "Fan Out",
				BindTopologyStage: orchestration.TopologyBindStageFanOut,
				CompleteWhen:      "topology_stage_complete",
				Next:              "spawn_child",
			},
			{
				ID:            "spawn_child",
				ActivityLabel: "Spawn Child",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "implement", Version: activeWorkflowVersion(t, h, "implement"), Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "reconcile-topo-child")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
	testutil.FailErr(t, "create session", err)

	// Seed run paused at gate so Resume -> ReconcileRun advances gate -> fan_out
	// inside a reconcile step and starts the fan_out topology from there.
	run := &api.WorkflowRun{
		ID:              uuid.NewString(),
		SessionID:       sess.ID,
		ProjectID:       sess.ProjectID,
		WorkflowID:      "options",
		WorkflowVersion: optionsVer,
		CurrentPhase:    "gate",
		Status:          api.WorkflowRunStatusPaused,
	}
	testutil.FailErr(t, "seed paused run", runstatetest.Start(ctx, h.Workflows.Manager.Store, run, dir, map[string]any{
		"workflow_request": map[string]any{"status": "resolved", "text": "test child spawn"},
	}))

	limits.enabled.Store(true)
	_, err = h.Workflows.Manager.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "resume run", err)

	waitTopologyStageComplete(t, h.Workflows.Manager, run.ID, orchestration.TopologyBindStageFanOut)

	testutil.WaitFor(t, "spawn_child starts its child run", func() bool {
		got, getErr := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
		if getErr != nil || got == nil || got.CurrentPhase != "spawn_child" || got.Status != api.WorkflowRunStatusPausedOnChild {
			return false
		}
		child, childErr := h.Workflows.Manager.Store.Runs.LatestChildByParentRunID(ctx, run.ID)
		return childErr == nil && child != nil
	})
}

// TestTopologyStartedInsideReconcileCompletesChildAndResumesParent verifies
// that when an advance inside ReconcileRun starts a child run's topology,
// finishing that topology into the child's terminal phase settles the parent.
func TestTopologyStartedInsideReconcileCompletesChildAndResumesParent(t *testing.T) {
	h := BuildForTest(t, WithAutoCompleteLegs(), WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)

	optionsVer := activeWorkflowVersion(t, h, "options")
	h.RegisterManifest(workflowdef.Manifest{
		ID:       "parent-topo-child",
		Version:  "1.0.0",
		Name:     "Parent Waiting On Topology Child",
		Phases:   []string{"wait_child", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "wait_child",
				ActivityLabel: "Wait Child",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "options", Version: optionsVer, Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	h.RegisterManifest(workflowdef.Manifest{
		ID:       "options",
		Version:  optionsVer,
		Name:     "Child Options Topology",
		Phases:   []string{"gate", "fan_out", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "gate", ActivityLabel: "Gate", CompleteWhen: "gates_satisfied", Next: "fan_out"},
			{
				ID:                "fan_out",
				ActivityLabel:     "Fan Out",
				BindTopologyStage: orchestration.TopologyBindStageFanOut,
				CompleteWhen:      "topology_stage_complete",
				Next:              "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})

	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "reconcile-topo-parent-resume")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
	testutil.FailErr(t, "create session", err)

	parentID := uuid.NewString()
	childID := uuid.NewString()
	parent := &api.WorkflowRun{
		ID:              parentID,
		SessionID:       sess.ID,
		ProjectID:       sess.ProjectID,
		WorkflowID:      "parent-topo-child",
		WorkflowVersion: "1.0.0",
		CurrentPhase:    "wait_child",
		Status:          api.WorkflowRunStatusPausedOnChild,
	}
	testutil.FailErr(t, "seed parent", runstatetest.Start(ctx, h.Workflows.Manager.Store, parent, dir, map[string]any{
		"child_run": map[string]any{"id": childID},
	}))
	child := &api.WorkflowRun{
		ID:              childID,
		SessionID:       sess.ID,
		ProjectID:       sess.ProjectID,
		ParentRunID:     &parentID,
		WorkflowID:      "options",
		WorkflowVersion: optionsVer,
		CurrentPhase:    "gate",
		Status:          api.WorkflowRunStatusPaused,
	}
	testutil.FailErr(t, "seed paused child", runstatetest.Start(ctx, h.Workflows.Manager.Store, child, dir, map[string]any{
		"workflow_request": map[string]any{"status": "resolved", "text": "test parent resume"},
	}))

	limits.enabled.Store(true)
	_, err = h.Workflows.Manager.Controls.Resume(ctx, child.ID)
	testutil.FailErr(t, "resume child", err)

	waitTopologyStageComplete(t, h.Workflows.Manager, child.ID, orchestration.TopologyBindStageFanOut)

	testutil.WaitFor(t, "parent settles and completes after child topology finishes", func() bool {
		got, getErr := h.Workflows.Manager.Store.Runs.Get(ctx, parent.ID)
		return getErr == nil && got != nil && got.CurrentPhase == "done" && got.Status == api.WorkflowRunStatusComplete
	})
}
