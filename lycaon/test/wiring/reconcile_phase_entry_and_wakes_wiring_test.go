package wiring

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/pkg/api"
)

func maxWakeSequence(wakes []actionoutcome.WakeRecord) uint64 {
	var max uint64
	for i := range wakes {
		if wakes[i].Sequence > max {
			max = wakes[i].Sequence
		}
	}
	return max
}

func wakesSince(wakes []actionoutcome.WakeRecord, after uint64) []actionoutcome.WakeRecord {
	var out []actionoutcome.WakeRecord
	for i := range wakes {
		if wakes[i].Sequence > after {
			out = append(out, wakes[i])
		}
	}
	return out
}

// TestPhaseEntryGateAcrossRequestStatesAndRestarts verifies that no phase work
// (child start, workers, or coordinator wake) begins while the start question
// is open, that an answered-not-begun run activates once across restarts with
// the person's answer text, and that an open question can still be answered
// after restart.
func TestPhaseEntryGateAcrossRequestStatesAndRestarts(t *testing.T) {
	const answerText = "Prefer embedded sqlite for local state."

	shapes := []struct {
		name string
	}{
		{name: "child"},
		{name: "workers"},
		{name: "neither"},
	}
	states := []struct {
		name string
	}{
		{name: "open"},
		{name: "answered_not_begun"},
		{name: "begun"},
	}

	for _, shape := range shapes {
		for _, state := range states {
			t.Run(shape.name+"/"+state.name, func(t *testing.T) {
				h := BuildForTest(t, WithAutoCompleteLegs(), WithRecordingLLM())
				limits := &enabledLoopLimits{}
				limits.enabled.Store(false)
				h.Sessions.Manager.Limits.SetProvider(limits)
				ctx := h.OwnerCtx(t, context.Background())
				dir := h.ProjectDir(t, "gate-"+shape.name+"-"+state.name)
				sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
				testutil.FailErr(t, "create session", err)

				wfID := "gate-" + shape.name
				reqSpec := &workflowdef.ManifestRequest{
					Cadence:  workflowdef.RequestCadenceOnce,
					Question: "What should this workflow focus on?",
				}
				switch shape.name {
				case "child":
					childManifest := workflowdef.Manifest{
						ID: "gate-child-target", Version: "1.0.0", Name: "Gate Child Target",
						Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "wrong default text"},
						Phases:   []string{"work", "done"},
						Controls: workflowdef.ManifestControls{},
						PhaseDefs: []workflowdef.PhaseDef{
							{ID: "work", ActivityLabel: "Work", OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true}, Next: "done"},
							{ID: "done", ActivityLabel: "Done", Terminal: true},
						},
					}
					h.RegisterManifest(childManifest)
					h.RegisterManifest(workflowdef.Manifest{
						ID: wfID, Version: "1.0.0", Name: "Gate Parent Child",
						Request:  reqSpec,
						Phases:   []string{"first", "done"},
						Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
						PhaseDefs: []workflowdef.PhaseDef{
							{
								ID: "first", ActivityLabel: "First",
								InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{WorkflowID: childManifest.ID, Version: childManifest.Version, Blueprint: workflowdef.ChildBlueprintNone},
								InvokeTrigger:  workflowdef.InvokeTriggerPhaseEnter,
								CompleteWhen:   "gates_satisfied",
								Gates:          []string{"child_run_complete"},
								Next:           "done",
							},
							{ID: "done", ActivityLabel: "Done", Terminal: true},
						},
					})
				case "workers":
					wfID = "options"
				case "neither":
					h.RegisterManifest(workflowdef.Manifest{
						ID: wfID, Version: "1.0.0", Name: "Gate Plain",
						Request:  reqSpec,
						Phases:   []string{"first", "done"},
						Controls: workflowdef.ManifestControls{},
						PhaseDefs: []workflowdef.PhaseDef{
							{ID: "first", ActivityLabel: "First", OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true}, Next: "done"},
							{ID: "done", ActivityLabel: "Done", Terminal: true},
						},
					})
				}

				wfVersion := "1.0.0"
				if wfID == "options" {
					wfVersion = activeWorkflowVersion(t, h, "options")
				}

				startReq := api.StartWorkflowRunRequest{WorkflowID: wfID, WorkflowVersion: wfVersion}
				if state.name == "begun" {
					startReq.Request = answerText
				}
				limits.enabled.Store(true)
				run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, startReq)
				testutil.FailErr(t, "StartHuman", err)
				h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

				if state.name == "answered_not_begun" {
					// Simulate answering the start question right before the app stops,
					// before ActivateInitial / MarkRequestPhaseActive ran.
					vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
					testutil.FailErr(t, "read open vars", err)
					manifest, err := h.Workflows.Manager.Resolver.ForRun(ctx, run)
					testutil.FailErr(t, "resolve manifest", err)
					vars = runstate.SetFeedbackResponse(vars, runstate.WorkflowRequestFeedbackID, answerText)
					vars = runstate.SetRequestState(vars, manifest.Request, runstate.RequestStatusResolved, answerText, "answer", 1, false)
					testutil.FailErr(t, "commit answered_not_begun vars", runstatetest.SaveVars(ctx, h.Workflows.Manager.Store, run, dir, vars))
				}

				// First restart and second restart.
				testutil.FailErr(t, "first RecoverOpenRuns", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
				h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
				wakesAfterFirst := len(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())

				testutil.FailErr(t, "second RecoverOpenRuns", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
				h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
				wakesAfterSecond := len(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())

				children, err := h.Workflows.Manager.Store.Runs.ListBySession(ctx, sess.ID, 32, nil)
				testutil.FailErr(t, "list session runs", err)
				childCount := 0
				var childRun *api.WorkflowRun
				for i := range children {
					if children[i].ParentRunID != nil && *children[i].ParentRunID == run.ID {
						childCount++
						childRun = &children[i]
					}
				}

				switch state.name {
				case "open":
					if childCount != 0 {
						t.Fatalf("open request started %d children on restart, want 0", childCount)
					}
					tasks, tErr := h.Workers.Tasks.ListByWorkflowRunID(ctx, run.ID)
					testutil.FailErr(t, "list tasks for open request", tErr)
					if len(tasks) != 0 {
						t.Fatalf("open request started %d worker tasks on restart, want 0", len(tasks))
					}
					if wakesAfterFirst != 0 || wakesAfterSecond != 0 {
						t.Fatalf("open request woke coordinator (%d, %d), want (0, 0)", wakesAfterFirst, wakesAfterSecond)
					}
					// The open question must still be answerable after restart.
					_, err = h.Workflows.Manager.Feedback.ResolveUserFeedback(ctx, sess.ID, run.ID, runstate.WorkflowRequestFeedbackID, answerText)
					testutil.FailErr(t, "answer open question after restart", err)
					h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
					if shape.name == "child" {
						gotChild, cErr := h.Workflows.Manager.Store.Runs.LatestChildByParentRunID(ctx, run.ID)
						testutil.FailErr(t, "load child after answer", cErr)
						if gotChild == nil {
							t.Fatal("child not started after answering open question")
						}
						childVars, vErr := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, gotChild.ID)
						testutil.FailErr(t, "read child vars after answer", vErr)
						if gotText, _ := runstate.DotPathString(childVars, "workflow_request.text"); gotText != answerText {
							t.Fatalf("child request text = %q, want %q", gotText, answerText)
						}
					}
				case "answered_not_begun", "begun":
					if wakesAfterSecond != wakesAfterFirst {
						t.Fatalf("second restart emitted extra wakes: %d -> %d", wakesAfterFirst, wakesAfterSecond)
					}
					switch shape.name {
					case "child":
						if childCount != 1 || childRun == nil {
							t.Fatalf("child count = %d, want 1", childCount)
						}
						childVars, vErr := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, childRun.ID)
						testutil.FailErr(t, "read child vars", vErr)
						if gotText, _ := runstate.DotPathString(childVars, "workflow_request.text"); gotText != answerText {
							t.Fatalf("child request text = %q, want %q", gotText, answerText)
						}
					case "workers":
						waitTopologyStageComplete(t, h.Workflows.Manager, run.ID, orchestration.TopologyBindStageFanOut)
						tasks, tErr := h.Workers.Tasks.ListByWorkflowRunID(ctx, run.ID)
						testutil.FailErr(t, "list tasks for workers shape", tErr)
						if len(tasks) == 0 {
							t.Fatal("expected workers to start for options fan_out")
						}
					case "neither":
						if wakesAfterFirst != 1 {
							t.Fatalf("plain first phase wakes = %d, want 1", wakesAfterFirst)
						}
					}
				}
			})
		}
	}
}

// TestChildFirstPhaseStartsWorkersWithoutRestart verifies that starting a child
// workflow whose first phase runs workers (options@1.0.1 starting in fan_out)
// runs those workers immediately through the real app hook without a restart,
// and retries cleanly if the first attempt fails.
func TestChildFirstPhaseStartsWorkersWithoutRestart(t *testing.T) {
	t.Run("starts_immediately_without_restart", func(t *testing.T) {
		h := BuildForTest(t, WithAutoCompleteLegs(), WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(true)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, context.Background())
		dir := h.ProjectDir(t, "child-options-workers")
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
		testutil.FailErr(t, "create session", err)

		optionsVer := activeWorkflowVersion(t, h, "options")
		h.RegisterManifest(workflowdef.Manifest{
			ID: "parent-calls-options", Version: "1.0.0", Name: "Parent Calls Options",
			Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What should options compare?"},
			Phases:   []string{"explore", "done"},
			Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
			PhaseDefs: []workflowdef.PhaseDef{
				{
					ID: "explore", ActivityLabel: "Explore",
					InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
						WorkflowID: "options", Version: optionsVer, Blueprint: workflowdef.ChildBlueprintOwn,
					},
					InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
					CompleteWhen:  "gates_satisfied",
					Gates:         []string{"child_run_complete"},
					Next:          "done",
				},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		})

		parent, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "parent-calls-options", WorkflowVersion: "1.0.0", Request: "Compare postgres and sqlite",
		})
		testutil.FailErr(t, "StartHuman parent", err)

		child, err := h.Workflows.Manager.Store.Runs.LatestChildByParentRunID(ctx, parent.ID)
		testutil.FailErr(t, "load child options run", err)
		if child == nil || child.WorkflowID != "options" {
			t.Fatalf("expected options child run, got %+v", child)
		}

		// Without any restart, options@1.0.1's fan_out workers must run once and advance to judge.
		waitTopologyStageComplete(t, h.Workflows.Manager, child.ID, orchestration.TopologyBindStageFanOut)
		WaitWorkflowPhase(t, ctx, h.Workflows.Manager, child.ID, "judge")
		tasks, err := h.Workers.Tasks.ListByWorkflowRunID(ctx, child.ID)
		testutil.FailErr(t, "list child worker tasks", err)
		if len(tasks) == 0 {
			t.Fatal("expected options child fan_out workers to have run")
		}
	})

	t.Run("retries_when_first_worker_start_failed", func(t *testing.T) {
		h := BuildForTest(t, WithAutoCompleteLegs(), WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(false)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, context.Background())
		dir := h.ProjectDir(t, "child-options-retry")
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
		testutil.FailErr(t, "create session", err)

		optionsVer := activeWorkflowVersion(t, h, "options")
		h.RegisterManifest(workflowdef.Manifest{
			ID: "parent-calls-options-retry", Version: "1.0.0", Name: "Parent Calls Options Retry",
			Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What should options compare?"},
			Phases:   []string{"explore", "done"},
			Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
			PhaseDefs: []workflowdef.PhaseDef{
				{
					ID: "explore", ActivityLabel: "Explore",
					InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
						WorkflowID: "options", Version: optionsVer, Blueprint: workflowdef.ChildBlueprintOwn,
					},
					InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
					CompleteWhen:  "gates_satisfied",
					Gates:         []string{"child_run_complete"},
					Next:          "done",
				},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		})

		transientErr := errors.New("transient worker start failure")
		var failOnce atomic.Bool
		failOnce.Store(true)
		origEnsure := h.Workflows.Manager.Children.EnsurePhaseWork
		h.Workflows.Manager.Children.EnsurePhaseWork = func(tCtx context.Context, r *api.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
			if r.WorkflowID == "options" && failOnce.Swap(false) {
				return workflow.WakeOutcomeError, transientErr
			}
			return origEnsure(tCtx, r, req)
		}

		_, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "parent-calls-options-retry", WorkflowVersion: "1.0.0", Request: "Compare postgres and sqlite",
		})
		if !errors.Is(err, transientErr) {
			t.Fatalf("first StartHuman err = %v, want %v", err, transientErr)
		}

		runs, err := h.Workflows.Manager.Store.Runs.ListBySession(ctx, sess.ID, 16, nil)
		testutil.FailErr(t, "list runs after failed child worker start", err)
		var parentID, childID string
		for i := range runs {
			if runs[i].WorkflowID == "parent-calls-options-retry" {
				parentID = runs[i].ID
			}
			if runs[i].WorkflowID == "options" {
				childID = runs[i].ID
			}
		}
		if parentID == "" || childID == "" {
			t.Fatalf("expected both parent and child runs to exist; got %+v", runs)
		}

		// Reconciling the parent sees the existing child and starts its first phase workers once.
		_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, parentID)
		testutil.FailErr(t, "ReconcileRun(parent) retries child workers", err)
		waitTopologyStageComplete(t, h.Workflows.Manager, childID, orchestration.TopologyBindStageFanOut)
		WaitWorkflowPhase(t, ctx, h.Workflows.Manager, childID, "judge")
	})
}

// TestWakeTableAndApprovalCancelsPreApprovalTurn verifies one wake per entered
// phase across every trigger, typed PhaseEntryPrompt delivery, canceling only
// the pre-approval turn on approval, zero wakes on a second ReconcileRun at the
// same revision, and HostObligationHeld read errors not claiming a wake.
func TestWakeTableAndApprovalCancelsPreApprovalTurn(t *testing.T) {
	t.Run("approval_cancels_pre_approval_turn_and_wakes_once_with_prompt", func(t *testing.T) {
		h := BuildForTest(t, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(false)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, context.Background())
		dir := h.ProjectDir(t, "approval-cancel-pre-turn")
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)

		h.RegisterManifest(workflowdef.Manifest{
			ID: "approval-wake-flow", Version: "1.0.0", Name: "Approval Wake Flow",
			Request:   &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "Ship the plan"},
			Blueprint: &workflowdef.BlueprintDef{Path: ".paintedwolf/blueprints/approval-wake.md"},
			Phases:    []string{"approve", "execute", "done"},
			Controls:  workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
			PhaseDefs: []workflowdef.PhaseDef{
				{
					ID: "approve", ActivityLabel: "Approve",
					HumanApproval: &workflowdef.HumanApprovalConfig{Readiness: "plan_stub_valid"},
					CompleteWhen:  "gates_satisfied",
					Gates:         []string{"human_approval"},
					Next:          "execute",
				},
				{
					ID: "execute", ActivityLabel: "Execute",
					AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
					OnEnter:            workflowdef.PhaseOnEnter{PromptCoordinator: true},
					Next:               "done",
				},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		})

		run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "approval-wake-flow", WorkflowVersion: "1.0.0", Request: "Ship the plan",
		})
		testutil.FailErr(t, "StartHuman", err)
		content := conditionstest.PlanWithTasks
		_, err = h.Workflows.Blueprints.Update(ctx, sess.ProjectID, run.BlueprintPath, &content, nil)
		testutil.FailErr(t, "write plan", err)
		bp, err := h.Workflows.Blueprints.Get(ctx, sess.ProjectID, run.BlueprintPath)
		testutil.FailErr(t, "get plan", err)

		// Start a running turn BEFORE approval and hold its LLM response.
		release := h.Recording.HoldResponses()
		defer release()
		limits.enabled.Store(true)
		preDone := make(chan error, 1)
		go func() {
			_, pErr := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "pre-approval question")
			preDone <- pErr
		}()
		waitCtx, cancelWait := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancelWait()
		_, err = awaitCoordinatorRequest(waitCtx, h.Recording, 0)
		testutil.FailErr(t, "await pre-approval turn request", err)

		current, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "reload run before approve", err)
		seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())

		advanced, err := h.Workflows.Manager.Approvals.ApprovePlan(
			ctx, sess.ProjectID, run.BlueprintPath, dir, run.ID,
			current.Revision, workflowdef.HashBlueprintContent(bp.Content),
		)
		testutil.FailErr(t, "ApprovePlan", err)
		if advanced.CurrentPhase != "execute" {
			t.Fatalf("phase after ApprovePlan = %q, want execute", advanced.CurrentPhase)
		}

		// Wait for the post-approval execute turn to reach the model while responses are still held.
		// Request 1 can only reach the model if ApprovePlan canceled request 0 and released the session lock.
		_, err = awaitCoordinatorRequest(waitCtx, h.Recording, 1)
		if err != nil {
			wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()
			t.Fatalf("await post-approval execute request: %v (reqs=%d running=%v wakes=%+v)",
				err, len(h.Recording.AllRequests()), h.Sessions.Manager.Runner.Execution.Running(sess.ID), wakes)
		}
		release()
		// Once request 1 completes, the canceled pre-approval Prompt call finishes its synchronous post-turn drain.
		select {
		case preErr := <-preDone:
			if preErr == nil {
				t.Fatal("expected pre-approval turn to be canceled, got nil error")
			}
		case <-waitCtx.Done():
			wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()
			t.Fatalf("pre-approval turn was not canceled by ApprovePlan (reqs=%d running=%v wakes=%+v)",
				len(h.Recording.AllRequests()), h.Sessions.Manager.Runner.Execution.Running(sess.ID), wakes)
		}
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

		wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
		if len(wakes) != 1 {
			t.Fatalf("approval wakes = %d (%+v), want 1", len(wakes), wakes)
		}
		if wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.RunID != run.ID || wakes[0].PhaseEntryPrompt.PhaseID != "execute" {
			t.Fatalf("approval wake PhaseEntryPrompt = %+v, want run=%s phase=execute", wakes[0].PhaseEntryPrompt, run.ID)
		}
		if wakes[0].State != api.WakeStateDelivered {
			t.Fatalf("approval wake state = %q, want delivered (not canceled)", wakes[0].State)
		}

		// A second ReconcileRun at the same revision must emit 0 additional wakes.
		_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, run.ID)
		testutil.FailErr(t, "second ReconcileRun", err)
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		wakesAfterSecond := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
		if len(wakesAfterSecond) != 1 {
			t.Fatalf("wakes after second ReconcileRun = %d, want 1", len(wakesAfterSecond))
		}
	})

	t.Run("triggers_wake_once_and_reconcile_same_revision_wakes_zero", func(t *testing.T) {
		triggers := []string{"person_start", "auto_advance", "manual_transition", "child_end", "resume", "app_start"}
		for _, trigger := range triggers {
			t.Run(trigger, func(t *testing.T) {
				h := BuildForTest(t, WithRecordingLLM())
				limits := &enabledLoopLimits{}
				limits.enabled.Store(false)
				h.Sessions.Manager.Limits.SetProvider(limits)
				ctx := h.OwnerCtx(t, context.Background())
				dir := h.ProjectDir(t, "wake-table-"+trigger)
				sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
				testutil.FailErr(t, "create session", err)

				h.RegisterManifest(workflowdef.Manifest{
					ID: "wake-child", Version: "1.0.0", Name: "Wake Child",
					Phases:   []string{"child_work", "done"},
					Controls: workflowdef.ManifestControls{},
					PhaseDefs: []workflowdef.PhaseDef{
						{ID: "child_work", ActivityLabel: "Child Work", Next: "done"},
						{ID: "done", ActivityLabel: "Done", Terminal: true},
					},
				})
				startAdvancePolicy := api.AdvanceWhenGateMetCoordinator
				var startGates []string
				var wakeFlowBlueprint *workflowdef.BlueprintDef
				if trigger == "auto_advance" {
					startAdvancePolicy = api.AdvanceWhenGateMetAuto
					startGates = []string{"plan_stub_valid"}
					wakeFlowBlueprint = &workflowdef.BlueprintDef{Path: ".paintedwolf/blueprints/auto-wake.md"}
				}
				h.RegisterManifest(workflowdef.Manifest{
					ID: "wake-flow", Version: "1.0.0", Name: "Wake Flow",
					Blueprint: wakeFlowBlueprint,
					Phases:    []string{"start", "next_phase", "wait_child", "after_child", "done"},
					Controls:  workflowdef.ManifestControls{},
					PhaseDefs: []workflowdef.PhaseDef{
						{
							ID: "start", ActivityLabel: "Start",
							AdvanceWhenGateMet: startAdvancePolicy,
							CompleteWhen:       "gates_satisfied",
							Gates:              startGates,
							OnEnter:            workflowdef.PhaseOnEnter{PromptCoordinator: true},
							Transitions: []workflowdef.PhaseTransitionDef{
								{ID: "to_next", To: "next_phase", Actors: []string{workflowdef.TransitionActorHuman}},
								{ID: "to_child", To: "wait_child", Actors: []string{workflowdef.TransitionActorHuman}},
							},
							Next: "next_phase",
						},
						{
							ID: "next_phase", ActivityLabel: "Next Phase",
							OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true},
							Next:    "done",
						},
						{
							ID: "wait_child", ActivityLabel: "Wait Child",
							AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
							InvokeWorkflow:     &workflowdef.InvokeWorkflowSpec{WorkflowID: "wake-child", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone},
							InvokeTrigger:      workflowdef.InvokeTriggerPhaseEnter,
							CompleteWhen:       "gates_satisfied",
							Gates:              []string{"child_run_complete"},
							Next:               "after_child",
						},
						{
							ID: "after_child", ActivityLabel: "After Child",
							OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true},
							Next:    "done",
						},
						{ID: "done", ActivityLabel: "Done", Terminal: true},
					},
				})

				var run *api.WorkflowRun
				var wantWakes int
				var wantPhase string
				var seqBefore uint64

				switch trigger {
				case "person_start":
					limits.enabled.Store(true)
					run, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
						WorkflowID: "wake-flow", WorkflowVersion: "1.0.0", Request: "go",
					})
					testutil.FailErr(t, "StartHuman", err)
					wantWakes = 1
					wantPhase = "start"
				case "auto_advance":
					run, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
						WorkflowID: "wake-flow", WorkflowVersion: "1.0.0", Request: "go",
					})
					testutil.FailErr(t, "StartHuman", err)
					h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
					testutil.WaitFor(t, "initial skipped wake settled", func() bool {
						return len(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()) >= 1
					})
					seqBefore = maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
					limits.enabled.Store(true)
					planContent := conditionstest.PlanWithTasks
					_, err = h.Workflows.Blueprints.Update(ctx, sess.ProjectID, run.BlueprintPath, &planContent, nil)
					testutil.FailErr(t, "write plan for plan_stub_valid", err)
					run, err = h.Workflows.Manager.Phases.TryAutoAdvance(ctx, run.ID)
					testutil.FailErr(t, "TryAutoAdvance", err)
					wantWakes = 1
					wantPhase = "next_phase"
				case "manual_transition":
					run, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
						WorkflowID: "wake-flow", WorkflowVersion: "1.0.0", Request: "go",
					})
					testutil.FailErr(t, "StartHuman", err)
					h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
					seqBefore = maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
					limits.enabled.Store(true)
					run, err = h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_next", workflowdef.TransitionActorHuman)
					testutil.FailErr(t, "FireTransition", err)
					wantWakes = 1
					wantPhase = "next_phase"
				case "child_end":
					run, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
						WorkflowID: "wake-flow", WorkflowVersion: "1.0.0", Request: "go",
					})
					testutil.FailErr(t, "StartHuman", err)
					run, err = h.Workflows.Manager.Phases.FireTransition(ctx, run.ID, "to_child", workflowdef.TransitionActorHuman)
					testutil.FailErr(t, "FireTransition to_child", err)
					child, cErr := h.Workflows.Manager.Store.Runs.LatestChildByParentRunID(ctx, run.ID)
					testutil.FailErr(t, "load child", cErr)
					h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
					seqBefore = maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
					limits.enabled.Store(true)
					_, err = h.Workflows.Manager.Phases.Advance(ctx, child.ID)
					testutil.FailErr(t, "complete child", err)
					wantWakes = 1
					wantPhase = "after_child"
				case "resume":
					run, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
						WorkflowID: "wake-flow", WorkflowVersion: "1.0.0", Request: "go",
					})
					testutil.FailErr(t, "StartHuman", err)
					_, err = h.Workflows.Manager.Controls.Pause(ctx, run.ID, "pause")
					testutil.FailErr(t, "Pause", err)
					h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
					seqBefore = maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
					limits.enabled.Store(true)
					run, err = h.Workflows.Manager.Controls.Resume(ctx, run.ID)
					testutil.FailErr(t, "Resume", err)
					wantWakes = 1
					wantPhase = ""
				case "app_start":
					run, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
						WorkflowID: "wake-flow", WorkflowVersion: "1.0.0", Request: "go",
					})
					testutil.FailErr(t, "StartHuman", err)
					h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
					seqBefore = maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
					limits.enabled.Store(true)
					testutil.FailErr(t, "RecoverOpenRuns", h.Workflows.Manager.Children.RecoverOpenRuns(ctx))
					wantWakes = 0
					wantPhase = ""
				}

				h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
				wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
				if len(wakes) != wantWakes {
					t.Fatalf("%s wakes = %d (%+v), want %d", trigger, len(wakes), wakes, wantWakes)
				}
				if wantPhase != "" {
					if wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.RunID != run.ID || wakes[0].PhaseEntryPrompt.PhaseID != wantPhase {
						cur, _ := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
						t.Fatalf("%s wake PhaseEntryPrompt = %+v (wake=%+v cur=%+v), want run=%s phase=%s", trigger, wakes[0].PhaseEntryPrompt, wakes[0], cur, run.ID, wantPhase)
					}
				}

				// Second ReconcileRun at the same revision must emit 0 wakes.
				if trigger != "app_start" {
					_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, run.ID)
					testutil.FailErr(t, "second ReconcileRun", err)
					h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
					wakesAfter := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
					if len(wakesAfter) != wantWakes {
						t.Fatalf("%s second ReconcileRun emitted extra wakes: %d -> %d", trigger, wantWakes, len(wakesAfter))
					}
				}
			})
		}
	})

	t.Run("host_obligation_read_error_does_not_claim_wake", func(t *testing.T) {
		h := BuildForTest(t, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(false)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, context.Background())
		dir := h.ProjectDir(t, "obligation-read-error")
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)

		h.RegisterManifest(workflowdef.Manifest{
			ID: "obligation-err-flow", Version: "1.0.0", Name: "Obligation Error Flow",
			Phases:   []string{"work", "done"},
			Controls: workflowdef.ManifestControls{},
			PhaseDefs: []workflowdef.PhaseDef{
				{ID: "work", ActivityLabel: "Work", OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true}, Next: "done"},
				{ID: "done", ActivityLabel: "Done", Terminal: true},
			},
		})

		run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "obligation-err-flow", WorkflowVersion: "1.0.0", Request: "go",
		})
		testutil.FailErr(t, "StartHuman", err)
		_, err = h.Workflows.Manager.Controls.Pause(ctx, run.ID, "pause")
		testutil.FailErr(t, "Pause", err)
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		wakesBefore := len(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())

		readErr := errors.New("obligation store read failed")
		origObligationRuns := h.Workflows.Manager.Obligations.Runs
		var failObligation atomic.Bool
		failObligation.Store(true)
		h.Workflows.Manager.Obligations.Runs = &failOnceObligationRuns{
			RunsRepository: origObligationRuns,
			fail:           &failObligation,
			err:            readErr,
		}

		limits.enabled.Store(true)
		if _, err := h.Workflows.Manager.Controls.Resume(ctx, run.ID); !errors.Is(err, readErr) {
			t.Fatalf("Resume with unreadable obligation err = %v, want %v", err, readErr)
		}
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if got := len(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()) - wakesBefore; got != 0 {
			t.Fatalf("wakes after unreadable obligation = %d, want 0", got)
		}

		// Once readable again, ReconcileRun at the same revision wakes ONCE.
		_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, run.ID)
		testutil.FailErr(t, "ReconcileRun after obligation readable again", err)
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if got := len(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()) - wakesBefore; got != 1 {
			t.Fatalf("wakes after recovery ReconcileRun = %d, want 1", got)
		}

		// Second ReconcileRun at the same revision wakes 0 times.
		_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, run.ID)
		testutil.FailErr(t, "second ReconcileRun", err)
		h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		if got := len(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()) - wakesBefore; got != 1 {
			t.Fatalf("wakes after second ReconcileRun = %d, want 1", got)
		}
	})
}

type failOnceObligationRuns struct {
	runstate.RunsRepository
	fail  *atomic.Bool
	phase string
	latch bool
	err   error
}

func (r *failOnceObligationRuns) ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	if r.phase != "" {
		run, err := r.RunsRepository.ActiveBySession(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		if run != nil && run.CurrentPhase == r.phase {
			if r.latch {
				if r.fail.Load() {
					return nil, r.err
				}
			} else if r.fail.Swap(false) {
				return nil, r.err
			}
		}
		return run, nil
	}
	if r.fail.Swap(false) {
		return nil, r.err
	}
	return r.RunsRepository.ActiveBySession(ctx, sessionID)
}

// TestFollowUpContextClearsCommandValuesForWorkersAndMultiStepConvergence
// verifies that moving into a worker phase via workflow_advance,
// workflow_transition, or a person's transition strips per-commit command
// values (operation_id, expected_revision) before starting background workers
// or converging multi-step phases, so workers finishing advance the run,
// workers failing fail the run, and multi-step convergence succeeds.
func TestFollowUpContextClearsCommandValuesForWorkersAndMultiStepConvergence(t *testing.T) {
	modes := []struct {
		name string
	}{
		{name: "tool_advance"},
		{name: "tool_transition"},
		{name: "human_transition"},
	}
	outcomes := []struct {
		name               string
		legOpt             Option
		expectRunFailed    bool
		expectFailedWorker bool
	}{
		{name: "workers_finish", legOpt: WithAutoCompleteLegs()},
		{name: "worker_dispatch_fails", legOpt: WithFailingLegs(), expectRunFailed: true},
		{name: "workers_fail", legOpt: WithAutoFailLegs(), expectRunFailed: true, expectFailedWorker: true},
	}

	for _, mode := range modes {
		for _, outcome := range outcomes {
			t.Run(mode.name+"/"+outcome.name, func(t *testing.T) {
				h := BuildForTest(t, outcome.legOpt, WithRecordingLLM())
				limits := &enabledLoopLimits{}
				limits.enabled.Store(false)
				h.Sessions.Manager.Limits.SetProvider(limits)
				ctx := h.OwnerCtx(t, context.Background())
				dir := h.ProjectDir(t, "followup-"+mode.name+"-"+outcome.name)
				sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureOrchestrate}, dir)
				testutil.FailErr(t, "create session", err)

				optionsVer := activeWorkflowVersion(t, h, "options")
				h.RegisterManifest(workflowdef.Manifest{
					ID: "options", Version: optionsVer, Name: "Options Tool Into Workers",
					Request:  &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "compare"},
					Phases:   []string{"prep", "fan_out", "done"},
					Controls: workflowdef.ManifestControls{},
					PhaseDefs: []workflowdef.PhaseDef{
						{
							ID: "prep", ActivityLabel: "Prep",
							Transitions: []workflowdef.PhaseTransitionDef{
								{ID: "start_workers", To: "fan_out", Actors: []string{workflowdef.TransitionActorCoordinator, workflowdef.TransitionActorHuman}},
							},
							Next: "fan_out",
						},
						{
							ID:                 "fan_out",
							ActivityLabel:      "Fan Out",
							AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
							BindTopologyStage:  orchestration.TopologyBindStageFanOut,
							CompleteWhen:       "topology_stage_complete",
							Next:               "done",
						},
						{ID: "done", ActivityLabel: "Done", Terminal: true},
					},
				})

				run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
					WorkflowID: "options", WorkflowVersion: optionsVer, Request: "compare choices",
				})
				testutil.FailErr(t, "StartHuman", err)
				if run.CurrentPhase != "prep" {
					t.Fatalf("initial phase = %q, want prep", run.CurrentPhase)
				}

				tctx := WiringToolContext(sess.ID, dir)
				tctx.Identity.Agent = "coordinator"
				tctx.Identity.ToolCallID = "call-" + mode.name + "-" + outcome.name
				switch mode.name {
				case "tool_advance":
					_, err = h.ToolRegistry.Run(ctx, "workflow_advance", map[string]any{}, tctx)
					testutil.FailErr(t, "workflow_advance", err)
				case "tool_transition":
					_, err = h.ToolRegistry.Run(ctx, "workflow_transition", map[string]any{"transition_id": "start_workers"}, tctx)
					testutil.FailErr(t, "workflow_transition", err)
				case "human_transition":
					revCtx := runstate.WithExpectedRevision(ctx, run.Revision)
					_, err = h.Workflows.Manager.Phases.FireTransition(revCtx, run.ID, "start_workers", workflowdef.TransitionActorHuman)
					testutil.FailErr(t, "human FireTransition", err)
				}

				if outcome.expectRunFailed {
					testutil.WaitFor(t, "run fails after worker failure", func() bool {
						got, getErr := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
						return getErr == nil && got != nil && got.Status == api.WorkflowRunStatusFailed
					})
					if outcome.expectFailedWorker {
						tasks, listErr := h.Workers.Tasks.ListByWorkflowRunID(ctx, run.ID)
						testutil.FailErr(t, "ListByWorkflowRunID", listErr)
						sawFailed := false
						for _, task := range tasks {
							if task.Status == api.WorkerStatusFailed {
								sawFailed = true
								break
							}
						}
						if !sawFailed {
							t.Fatalf("expected at least one started worker to settle as failed, got %+v", tasks)
						}
					}
				} else {
					testutil.WaitFor(t, "run advances to done after workers finish", func() bool {
						got, getErr := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
						return getErr == nil && got != nil && got.CurrentPhase == "done" && got.Status == api.WorkflowRunStatusComplete
					})
				}
			})
		}
	}

	t.Run("tool_advance_converges_through_two_met_phases", func(t *testing.T) {
		h := BuildForTest(t, WithRecordingLLM())
		limits := &enabledLoopLimits{}
		limits.enabled.Store(false)
		h.Sessions.Manager.Limits.SetProvider(limits)
		ctx := h.OwnerCtx(t, context.Background())
		dir := h.ProjectDir(t, "followup-two-met-phases")
		sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
		testutil.FailErr(t, "create session", err)

		h.RegisterManifest(workflowdef.Manifest{
			ID: "two-met-phases", Version: "1.0.0", Name: "Two Met Phases",
			Phases:   []string{"first", "mid1", "mid2", "final"},
			Controls: workflowdef.ManifestControls{},
			PhaseDefs: []workflowdef.PhaseDef{
				{ID: "first", ActivityLabel: "First", Next: "mid1"},
				{
					ID: "mid1", ActivityLabel: "Mid 1",
					AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
					OnEnter:            workflowdef.PhaseOnEnter{Obligations: []workflowdef.ObligationDef{{Kind: "noop"}}},
					Next:               "mid2",
				},
				{
					ID: "mid2", ActivityLabel: "Mid 2",
					AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
					OnEnter:            workflowdef.PhaseOnEnter{Obligations: []workflowdef.ObligationDef{{Kind: "noop"}}},
					Next:               "final",
				},
				{ID: "final", ActivityLabel: "Final", Next: ""},
			},
		})

		run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
			WorkflowID: "two-met-phases", WorkflowVersion: "1.0.0", Request: "converge",
		})
		testutil.FailErr(t, "StartHuman", err)

		tctx := WiringToolContext(sess.ID, dir)
		tctx.Identity.Agent = "coordinator"
		tctx.Identity.ToolCallID = "call-two-met-phases"
		_, err = h.ToolRegistry.Run(ctx, "workflow_advance", map[string]any{}, tctx)
		testutil.FailErr(t, "workflow_advance through two met phases", err)

		got, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "reload converged run", err)
		if got.CurrentPhase != "final" {
			t.Fatalf("phase after two-step convergence = %q, want final", got.CurrentPhase)
		}

		// Repeat of the exact tool call still finds its receipt and succeeds.
		_, err = h.ToolRegistry.Run(ctx, "workflow_advance", map[string]any{}, tctx)
		testutil.FailErr(t, "repeat workflow_advance tool call", err)
	})
}

func TestPhaseWakeMatchesCommittedTransitionAcrossReplayAndFailure(t *testing.T) {
	t.Run("fire_transition_into_prompted_phase_with_reenter_leg", testReplayWakeFireTransition)
	t.Run("advance_into_prompted_phase", testReplayWakeAdvance)
	t.Run("approval_preserves_prompt_and_after_approval_cancel_and_later_stop_holds", testReplayWakeApprovalAndStop)
	t.Run("self_reenter_preserves_reentry_wake", testReplayWakeSelfReenter)
	t.Run("resume_after_pause_is_ordinary_resume", testReplayWakeResume)
}

func testReplayWakeFireTransition(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "replay-wake-fire")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "replay-fire-flow", Version: "1.0.0", Name: "Replay Fire Flow",
		Phases:   []string{"critique", "review", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "critique", ActivityLabel: "Critique", Next: "done",
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "to_review", To: "review", Actors: []string{workflowdef.TransitionActorHuman}},
				},
			},
			{
				ID: "review", ActivityLabel: "Review", Next: "done",
				OnEnter:   workflowdef.PhaseOnEnter{PromptCoordinator: true},
				OnReenter: workflowdef.PhaseOnReenter{InjectKick: "worker.task.finished", ReenterLeg: "review-leg:{session_id}"},
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "replay-fire-flow", WorkflowVersion: "1.0.0", Request: "check",
	})
	testutil.FailErr(t, "StartHuman", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	readErr := errors.New("obligation read failed")
	var failOnce atomic.Bool
	failOnce.Store(true)
	h.Workflows.Manager.Obligations.Runs = &failOnceObligationRuns{RunsRepository: h.Workflows.Manager.Obligations.Runs, fail: &failOnce, phase: "review", err: readErr}

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	limits.enabled.Store(true)
	cmdCtx := runstate.WithExpectedRevision(ctx, run.Revision)
	if _, err := h.Workflows.Manager.Phases.FireTransition(cmdCtx, run.ID, "to_review", workflowdef.TransitionActorHuman); !errors.Is(err, readErr) {
		t.Fatalf("first FireTransition err = %v, want %v", err, readErr)
	}
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	if got := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore); len(got) != 0 {
		t.Fatalf("wakes after failed obligation read = %+v, want 0", got)
	}

	entryRev, bumpedRev := bumpRunRevisionWithLaterWrite(t, h, ctx, run.ID, dir)

	replayed, err := h.Workflows.Manager.Phases.FireTransition(cmdCtx, run.ID, "to_review", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "repeat FireTransition", err)
	if replayed.Revision != bumpedRev {
		t.Fatalf("replay FireTransition revision = %d, want %d (later write after entry %d)", replayed.Revision, bumpedRev, entryRev)
	}
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 || wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.RunID != run.ID || wakes[0].PhaseEntryPrompt.PhaseID != "review" || wakes[0].PhaseEntryPrompt.EntryID != entryRev {
		t.Fatalf("replay FireTransition wakes = %+v, want 1 entry wake with PhaseEntryPrompt for review entry rev %d (current rev %d)", wakes, entryRev, replayed.Revision)
	}

	// Repeat after success must emit 0 additional wakes.
	_, err = h.Workflows.Manager.Phases.FireTransition(cmdCtx, run.ID, "to_review", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "second repeat FireTransition", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	if after := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore); len(after) != 1 {
		t.Fatalf("wakes after second repeat FireTransition = %d, want 1", len(after))
	}
}

func testReplayWakeAdvance(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "replay-wake-advance")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "replay-adv-flow", Version: "1.0.0", Name: "Replay Advance Flow",
		Phases:   []string{"start", "next_phase", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "start", ActivityLabel: "Start", Next: "next_phase"},
			{ID: "next_phase", ActivityLabel: "Next", OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true}, Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "replay-adv-flow", WorkflowVersion: "1.0.0", Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	readErr := errors.New("obligation read failed")
	var failOnce atomic.Bool
	failOnce.Store(true)
	h.Workflows.Manager.Obligations.Runs = &failOnceObligationRuns{RunsRepository: h.Workflows.Manager.Obligations.Runs, fail: &failOnce, phase: "next_phase", err: readErr}

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	limits.enabled.Store(true)
	cmdCtx := runstate.WithExpectedRevision(ctx, run.Revision)
	if _, err := h.Workflows.Manager.Phases.Advance(cmdCtx, run.ID); !errors.Is(err, readErr) {
		t.Fatalf("first Advance err = %v, want %v", err, readErr)
	}
	entryRev, bumpedRev := bumpRunRevisionWithLaterWrite(t, h, ctx, run.ID, dir)

	replayed, err := h.Workflows.Manager.Phases.Advance(cmdCtx, run.ID)
	testutil.FailErr(t, "repeat Advance", err)
	if replayed.Revision != bumpedRev {
		t.Fatalf("replay Advance revision = %d, want %d (later write after entry %d)", replayed.Revision, bumpedRev, entryRev)
	}
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 || wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "next_phase" || wakes[0].PhaseEntryPrompt.EntryID != entryRev {
		t.Fatalf("replay Advance wakes = %+v, want 1 entry wake with PhaseEntryPrompt for next_phase entry rev %d (current rev %d)", wakes, entryRev, replayed.Revision)
	}
	_, err = h.Workflows.Manager.Phases.Advance(cmdCtx, run.ID)
	testutil.FailErr(t, "second repeat Advance", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	if after := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore); len(after) != 1 {
		t.Fatalf("wakes after second repeat Advance = %d, want 1", len(after))
	}
}

func testReplayWakeApprovalAndStop(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "replay-wake-approval")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "replay-approval-flow", Version: "1.0.0", Name: "Replay Approval Flow",
		Request:   &workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Default: "Ship it"},
		Blueprint: &workflowdef.BlueprintDef{Path: ".paintedwolf/blueprints/replay-approval.md"},
		Phases:    []string{"approve", "execute", "done"},
		Controls:  workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "approve", ActivityLabel: "Approve",
				HumanApproval: &workflowdef.HumanApprovalConfig{Readiness: "plan_stub_valid"},
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"human_approval"},
				Next:          "execute",
			},
			{
				ID: "execute", ActivityLabel: "Execute",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
				OnEnter:            workflowdef.PhaseOnEnter{PromptCoordinator: true},
				Next:               "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "replay-approval-flow", WorkflowVersion: "1.0.0", Request: "Ship it",
	})
	testutil.FailErr(t, "StartHuman", err)
	content := conditionstest.PlanWithTasks
	_, err = h.Workflows.Blueprints.Update(ctx, sess.ProjectID, run.BlueprintPath, &content, nil)
	testutil.FailErr(t, "write blueprint", err)
	bp, err := h.Workflows.Blueprints.Get(ctx, sess.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "get blueprint", err)
	digest := workflowdef.HashBlueprintContent(bp.Content)

	// Start a pre-approval turn so approval cancels it.
	release := h.Recording.HoldResponses()
	defer release()
	limits.enabled.Store(true)
	preDone := make(chan error, 1)
	go func() {
		_, pErr := h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "pre-approval")
		preDone <- pErr
	}()
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancelWait()
	_, err = awaitCoordinatorRequest(waitCtx, h.Recording, 0)
	testutil.FailErr(t, "await pre-approval request", err)

	run, err = h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "reload approve run", err)

	readErr := errors.New("obligation read failed")
	var failObligation atomic.Bool
	failObligation.Store(true)
	h.Workflows.Manager.Obligations.Runs = &failOnceObligationRuns{RunsRepository: h.Workflows.Manager.Obligations.Runs, fail: &failObligation, phase: "execute", latch: true, err: readErr}

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	if _, err := h.Workflows.Manager.Approvals.ApprovePlan(ctx, sess.ProjectID, run.BlueprintPath, dir, run.ID, run.Revision, digest); !errors.Is(err, readErr) {
		t.Fatalf("first ApprovePlan err = %v, want %v", err, readErr)
	}
	select {
	case preErr := <-preDone:
		if preErr == nil {
			t.Fatal("expected pre-approval turn to be canceled")
		}
	case <-waitCtx.Done():
		t.Fatal("pre-approval turn was not canceled")
	}
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	failObligation.Store(false)
	entryRev, bumpedRev := bumpRunRevisionWithLaterWrite(t, h, ctx, run.ID, dir)

	// Repeat ApprovePlan recovers with the committed PhaseEntryPrompt AND AfterApprovalCancel.
	approved, err := h.Workflows.Manager.Approvals.ApprovePlan(ctx, sess.ProjectID, run.BlueprintPath, dir, run.ID, run.Revision, digest)
	testutil.FailErr(t, "repeat ApprovePlan", err)
	if approved.Revision != bumpedRev {
		t.Fatalf("replay ApprovePlan revision = %d, want %d (later write after entry %d)", approved.Revision, bumpedRev, entryRev)
	}
	_, err = awaitCoordinatorRequest(waitCtx, h.Recording, 1)
	if err != nil {
		t.Fatalf("post-approval turn did not start on replay: %v (wakes=%+v)", err, wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore))
	}
	release()
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 || wakes[0].PhaseEntryPrompt == nil || wakes[0].PhaseEntryPrompt.PhaseID != "execute" || wakes[0].PhaseEntryPrompt.EntryID != entryRev {
		t.Fatalf("replay ApprovePlan wakes = %+v, want 1 entry wake with PhaseEntryPrompt for execute entry rev %d (current rev %d)", wakes, entryRev, approved.Revision)
	}

	// Repeat after success emits 0 additional wakes.
	_, err = h.Workflows.Manager.Approvals.ApprovePlan(ctx, sess.ProjectID, run.BlueprintPath, dir, run.ID, run.Revision, digest)
	testutil.FailErr(t, "second repeat ApprovePlan", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	if after := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore); len(after) != 1 {
		t.Fatalf("wakes after second repeat ApprovePlan = %d, want 1", len(after))
	}

	// A later explicit stop stays effective, and Pause -> Resume does not carry AfterApprovalCancel or PhaseEntryPrompt.
	h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Waits.StopSleep(ctx, sess.ID)
	_, err = h.Workflows.Manager.Controls.Pause(ctx, run.ID, "pause after approval")
	testutil.FailErr(t, "Pause", err)
	seqResume := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	_, err = h.Workflows.Manager.Controls.Resume(ctx, run.ID)
	testutil.FailErr(t, "Resume", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	resumeWakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqResume)
	if len(resumeWakes) != 1 || resumeWakes[0].State != api.WakeStateDropped || resumeWakes[0].Reason != api.WakeReasonUserStopped || resumeWakes[0].PhaseEntryPrompt != nil {
		t.Fatalf("resume after stop wakes = %+v, want dropped user_stopped without PhaseEntryPrompt", resumeWakes)
	}
}

func bumpRunRevisionWithLaterWrite(t *testing.T, h *Harness, ctx context.Context, runID, dir string) (entryRev, bumpedRev int64) {
	t.Helper()
	entered, err := h.Workflows.Manager.Store.Runs.Get(ctx, runID)
	testutil.FailErr(t, "get entered run", err)
	entryRev = entered.Revision
	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, runID)
	testutil.FailErr(t, "get entered vars", err)
	vars["later_write"] = true
	testutil.FailErr(t, "later write UpdateVars", h.Workflows.Manager.Store.State.UpdateVars(ctx, entered, dir, vars))
	if entered.Revision <= entryRev {
		t.Fatalf("later write revision = %d, want > %d", entered.Revision, entryRev)
	}
	return entryRev, entered.Revision
}

func testReplayWakeSelfReenter(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "replay-wake-reenter")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "replay-reenter-flow", Version: "1.0.0", Name: "Replay Reenter Flow",
		Blueprint: &workflowdef.BlueprintDef{Path: ".paintedwolf/blueprints/replay-reenter.md"},
		Phases:    []string{"work", "done"},
		Controls:  workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID: "work", ActivityLabel: "Work", Next: "work",
				AdvanceWhenGateMet: api.AdvanceWhenGateMetAuto,
				CompleteWhen:       "gates_satisfied",
				Gates:              []string{"plan_stub_valid"},
				OnEnter:            workflowdef.PhaseOnEnter{PromptCoordinator: true},
				OnReenter:          workflowdef.PhaseOnReenter{ReenterLeg: "reenter-leg:{session_id}"},
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "replay-reenter-flow", WorkflowVersion: "1.0.0", Request: "loop",
	})
	testutil.FailErr(t, "StartHuman", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	content := conditionstest.PlanWithTasks
	_, err = h.Workflows.Blueprints.Update(ctx, sess.ProjectID, run.BlueprintPath, &content, nil)
	testutil.FailErr(t, "write blueprint", err)

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	limits.enabled.Store(true)
	reentered, err := h.Workflows.Manager.Phases.TryAutoAdvance(ctx, run.ID)
	testutil.FailErr(t, "self-reenter TryAutoAdvance", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 || wakes[0].PhaseEntryPrompt != nil || wakes[0].Anchor != string(anchor.LegFinished) {
		t.Fatalf("self-reenter wakes = %+v, want 1 leg.finished reentry wake without PhaseEntryPrompt", wakes)
	}
	// Clear gate so ReconcileRun checks the same revision without re-advancing.
	empty := ""
	_, err = h.Workflows.Blueprints.Update(ctx, sess.ProjectID, run.BlueprintPath, &empty, nil)
	testutil.FailErr(t, "clear blueprint", err)
	_, err = h.Workflows.Manager.Children.ReconcileRun(ctx, reentered.ID)
	testutil.FailErr(t, "reconcile after self-reenter", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	if after := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore); len(after) != 1 {
		t.Fatalf("wakes after reconcile self-reenter = %d, want 1", len(after))
	}
}

func testReplayWakeResume(t *testing.T) {
	h := BuildForTest(t, WithRecordingLLM())
	limits := &enabledLoopLimits{}
	limits.enabled.Store(false)
	h.Sessions.Manager.Limits.SetProvider(limits)
	ctx := h.OwnerCtx(t, context.Background())
	dir := h.ProjectDir(t, "replay-wake-resume")
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
	testutil.FailErr(t, "create session", err)

	h.RegisterManifest(workflowdef.Manifest{
		ID: "replay-resume-flow", Version: "1.0.0", Name: "Replay Resume Flow",
		Phases:   []string{"work", "done"},
		Controls: workflowdef.ManifestControls{},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", ActivityLabel: "Work", OnEnter: workflowdef.PhaseOnEnter{PromptCoordinator: true}, Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	})
	run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "replay-resume-flow", WorkflowVersion: "1.0.0", Request: "go",
	})
	testutil.FailErr(t, "StartHuman", err)
	paused, err := h.Workflows.Manager.Controls.Pause(ctx, run.ID, "hold")
	testutil.FailErr(t, "Pause", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	readErr := errors.New("obligation read failed")
	var failOnce atomic.Bool
	failOnce.Store(true)
	h.Workflows.Manager.Obligations.Runs = &failOnceObligationRuns{RunsRepository: h.Workflows.Manager.Obligations.Runs, fail: &failOnce, phase: "work", err: readErr}

	seqBefore := maxWakeSequence(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot())
	limits.enabled.Store(true)
	cmdCtx := runstate.WithExpectedRevision(ctx, paused.Revision)
	if _, err := h.Workflows.Manager.Controls.Resume(cmdCtx, run.ID); !errors.Is(err, readErr) {
		t.Fatalf("first Resume err = %v, want %v", err, readErr)
	}
	_, err = h.Workflows.Manager.Controls.Resume(cmdCtx, run.ID)
	testutil.FailErr(t, "repeat Resume", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	wakes := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore)
	if len(wakes) != 1 || wakes[0].PhaseEntryPrompt != nil || wakes[0].Anchor != string(anchor.PhaseAdvanced) {
		t.Fatalf("replay Resume wakes = %+v, want 1 ordinary phase.advanced resume wake without PhaseEntryPrompt", wakes)
	}
	_, err = h.Workflows.Manager.Controls.Resume(cmdCtx, run.ID)
	testutil.FailErr(t, "second repeat Resume", err)
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	if after := wakesSince(h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot(), seqBefore); len(after) != 1 {
		t.Fatalf("wakes after second repeat Resume = %d, want 1", len(after))
	}
}

func awaitCoordinatorRequest(ctx context.Context, rec *llmtest.RecordingClient, index int) (modelcall.CompletionRequest, error) {
	seen := 0
	for i := 0; ; i++ {
		req, err := rec.AwaitRequest(ctx, i)
		if err != nil {
			return modelcall.CompletionRequest{}, err
		}
		if len(req.Tools) == 0 {
			continue
		}
		if seen == index {
			return req, nil
		}
		seen++
	}
}

var _ = workflow.WakeOutcomeWoken
