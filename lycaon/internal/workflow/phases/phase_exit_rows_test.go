package phases_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workflowrowstest"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runrows"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func rowsOf(t *testing.T, mgr *workflow.RunManager) *workflowrowstest.Writer {
	t.Helper()
	database, ok := testManagerDBs.Load(mgr)
	if !ok {
		t.Fatal("no test database registered for manager")
	}
	return workflowrowstest.New(t, database.(db.Handle), mgr)
}

// leavePhase inserts one phase_exits row. An empty transition is left out.
func leavePhase(t *testing.T, rows *workflowrowstest.Writer, sessionID, transition string) (recordcommits.RowResult, error) {
	t.Helper()
	row := map[string]any{}
	if transition != "" {
		row["transition_id"] = transition
	}
	results, err := rows.Insert(t.Context(), sessionID, runrows.LeavePhase, row)
	if err != nil {
		return recordcommits.RowResult{}, err
	}
	return results[0], nil
}

func currentPhase(t *testing.T, mgr *workflow.RunManager, runID string) string {
	t.Helper()
	run, err := mgr.Store.Runs.Get(t.Context(), runID)
	testutil.FailErr(t, "read run", err)
	return run.CurrentPhase
}

// startTwoPhaseRun starts a run whose first phase the coordinator leaves.
func startTwoPhaseRun(t *testing.T, mgr *workflow.RunManager, first workflowdef.PhaseDef) *api.WorkflowRun {
	t.Helper()
	first.ID, first.Next = "stub", "research"
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "two-phases", Version: "1.0.0", PhaseDefs: []workflowdef.PhaseDef{first, {ID: "research"}},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"two-phases@1.0.0": manifest})
	run, err := startRun(t.Context(), mgr, "sess-1", "two-phases", "1.0.0")
	testutil.FailErr(t, "start run", err)
	return run
}

func TestAPhaseExitRowTakesTheNextStep(t *testing.T) {
	for _, name := range []string{"", "next"} {
		t.Run("transition "+name, func(t *testing.T) {
			mgr, _, _, _ := testManagerWithRegistry(t)
			run := startTwoPhaseRun(t, mgr, workflowdef.PhaseDef{AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator})
			left, err := leavePhase(t, rowsOf(t, mgr), "sess-1", name)
			testutil.FailErr(t, "leave phase", err)
			if left.Outcome != "left" || left.Other != "research" || currentPhase(t, mgr, run.ID) != "research" {
				t.Fatalf("result = %+v, phase = %s", left, currentPhase(t, mgr, run.ID))
			}
		})
	}
}

// The work that a phase owes on entry starts once, also when the host ends
// between the exit's commit and what follows from it.
func TestAPhaseLeftByARowStartsItsWorkAfterARestart(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped %v", stopped), func(t *testing.T) {
			mgr, _, _, _ := testManagerWithRegistry(t)
			entered := 0
			obligation := &stubWorkflowObligation{status: api.WorkflowRunObligation{Kind: "scan", Status: api.ObligationStatusEmpty}}
			obligation.onEnter = func(*api.WorkflowRun) {
				entered++
				obligation.status.Status = api.ObligationStatusPending
			}
			wireTestObligation(t, mgr, obligation)
			owing := obligationTestManifest()
			owing.PhaseDefs = append([]workflowdef.PhaseDef{{ID: "stub", Next: "ingest", AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator}}, owing.PhaseDefs...)
			mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"obligationtest@1.0.0": workflowdef.FinalizeManifest(owing)})
			run, err := startRun(t.Context(), mgr, "sess-1", "obligationtest", "1.0.0")
			testutil.FailErr(t, "start run", err)
			rows := rowsOf(t, mgr)
			rows.Stop = stopped
			_, err = leavePhase(t, rows, "sess-1", "")
			testutil.FailErr(t, "leave phase", err)
			if stopped && entered != 0 {
				t.Fatalf("the stopped host started the work %d times", entered)
			}
			_, err = mgr.Children.ReconcileRun(t.Context(), run.ID)
			testutil.FailErr(t, "recover the run", err)
			if got := currentPhase(t, mgr, run.ID); entered != 1 || got != "ingest" {
				t.Fatalf("phase %s started its work %d times", got, entered)
			}
		})
	}
}

// A refused exit names what the phase lacks and the exits that are open now.
func TestARefusedPhaseExitStatesTheOpenExits(t *testing.T) {
	mgr, _, _, _ := testManagerWithRegistry(t)
	run := startTwoPhaseRun(t, mgr, workflowdef.PhaseDef{
		CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"plan_stub_valid"},
		AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator,
	})
	_, err := leavePhase(t, rowsOf(t, mgr), "sess-1", "")
	reject := workflowrowstest.RequireRefusal(t, err, policycode.WorkflowTransitionNotArmed)
	leaves, _ := reject.Data["failed_leaves"].([]string)
	if !slices.Contains(leaves, "plan_stub_valid") || reject.Data["phase"] != "stub" || reject.Data["next_phase_open"] != false {
		t.Fatalf("refusal = %+v", reject.Data)
	}
	if got := currentPhase(t, mgr, run.ID); got != "stub" {
		t.Fatalf("a refused exit left the phase for %s", got)
	}
}

func TestPhaseExitRowsAreRefusedWhereNoExitIsTheirs(t *testing.T) {
	t.Run("no run", func(t *testing.T) {
		mgr, _, _, _ := testManagerWithRegistry(t)
		_, err := leavePhase(t, rowsOf(t, mgr), "sess-1", "")
		workflowrowstest.RequireRefusal(t, err, policycode.WorkflowTransitionInactive)
	})
	t.Run("host leaves the phase", func(t *testing.T) {
		mgr, _, blueprints, _ := testManagerWithRegistry(t)
		run, err := startRun(t.Context(), mgr, "sess-1", "plan", "1.0.1")
		testutil.FailErr(t, "start run", err)
		run = completePlanIntakeT(t.Context(), t, mgr, run)
		run, err = completePlanResearchAtDepthNone(t.Context(), mgr, run)
		testutil.FailErr(t, "complete research", err)
		seedValidPlanContent(t, blueprints, run.BlueprintPath)
		_, err = mgr.Phases.TryAutoAdvance(t.Context(), run.ID)
		testutil.FailErr(t, "leave expand", err)
		_, err = leavePhase(t, rowsOf(t, mgr), "sess-1", "")
		workflowrowstest.RequireRefusal(t, err, policycode.WorkflowAdvanceNotCoordinatorMode)
	})
	t.Run("open question", func(t *testing.T) {
		mgr, _, _, _ := testManagerWithRegistry(t)
		run := startTwoPhaseRun(t, mgr, workflowdef.PhaseDef{
			CompleteWhen: "user_feedback_received:stub",
			OnEnter:      workflowdef.PhaseOnEnter{RequestUserFeedback: &workflowdef.UserFeedbackPrompt{Prompt: "Which API?"}},
		})
		_, err := leavePhase(t, rowsOf(t, mgr), "sess-1", "")
		workflowrowstest.RequireRefusal(t, err, policycode.WorkflowFeedbackPending)
		if got := currentPhase(t, mgr, run.ID); got != "stub" {
			t.Fatalf("phase = %s", got)
		}
	})
}

// The host leaves a phase by itself once. The coordinator's next exit learns of
// that and does nothing more, and the one after it is its own.
func TestAnExitAfterTheHostsOwnIsToldOnce(t *testing.T) {
	mgr, _, _, dir := testManagerWithRegistry(t)
	run := startTwoPhaseRun(t, mgr, workflowdef.PhaseDef{AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator})
	rows := rowsOf(t, mgr)

	vars := runstate.SetHostVar(nil, runstate.HostAutoAdvancedFromKey, "intake")
	testutil.FailErr(t, "ask a question", mgr.Store.State.UpdateVars(t.Context(), run, dir, withPendingFeedback(vars, "stub", "clarify scope")))
	_, err := leavePhase(t, rows, "sess-1", "")
	workflowrowstest.RequireRefusal(t, err, policycode.WorkflowFeedbackPending)
	kept, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read variables", err)
	if kept[runstate.HostAutoAdvancedFromKey] != "intake" {
		t.Fatal("a refused exit spent the host's own exit")
	}
	delete(kept, "user_feedback")
	run, err = mgr.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "read run", err)
	testutil.FailErr(t, "answer the question", mgr.Store.State.UpdateVars(t.Context(), run, dir, kept))

	for _, want := range []struct{ outcome, phase string }{{"already_left", "stub"}, {"left", "research"}} {
		left, err := leavePhase(t, rows, "sess-1", "")
		testutil.FailErr(t, "leave phase", err)
		if left.Outcome != want.outcome || left.Other != want.phase || currentPhase(t, mgr, run.ID) != want.phase {
			t.Fatalf("result = %+v, want %+v", left, want)
		}
	}
}

// Only an exit that the host took by itself is one the coordinator is told of,
// and only until the run goes on: an accepted review and then a person's approval
// leave nothing to tell.
func TestAnAdvanceOfAPersonLeavesNoMark(t *testing.T) {
	mgr, _, _, dir := testManagerWithRegistry(t)
	run := startTwoPhaseRun(t, mgr, workflowdef.PhaseDef{AdvanceWhenGateMet: api.AdvanceWhenGateMetCoordinator})
	testutil.FailErr(t, "mark the host's own exit", mgr.Store.State.UpdateVars(t.Context(), run, dir, runstate.SetHostVar(nil, runstate.HostAutoAdvancedFromKey, "intake")))
	_, err := mgr.Phases.Advance(t.Context(), run.ID)
	testutil.FailErr(t, "advance", err)
	vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read variables", err)
	if _, marked := vars[runstate.HostAutoAdvancedFromKey]; marked {
		t.Fatal("a person's advance is marked as the host's own")
	}
}

func TestAPhaseExitRowTakesADeclaredChoice(t *testing.T) {
	for _, tc := range []struct {
		name, transition string
		prepare          func(*testing.T, *workflow.RunManager, *api.WorkflowRun, string)
		phase            string
		refused          policycode.Code
	}{
		{name: "one arm", transition: "critique", phase: "review"},
		{name: "other arm", transition: "deepen", phase: "research_more"},
		{name: "a person's choice", transition: "side_quest", refused: policycode.WorkflowTransitionActorDenied},
		{name: "unknown choice", transition: "nope", refused: policycode.WorkflowTransitionUnknown},
		{name: "open approval", transition: "critique", phase: "review", prepare: func(t *testing.T, mgr *workflow.RunManager, run *api.WorkflowRun, dir string) {
			vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
			testutil.FailErr(t, "read variables", err)
			vars = runstate.SetHostVar(vars, "human_approval.active", true)
			testutil.FailErr(t, "open approval", mgr.Store.State.UpdateVars(t.Context(), run, dir, vars))
			if scaffoldvars.HasPendingUserInput(vars) {
				t.Fatal("an open approval counts as an open question")
			}
		}},
		{name: "open question", transition: "critique", refused: policycode.WorkflowFeedbackPending, prepare: func(t *testing.T, mgr *workflow.RunManager, run *api.WorkflowRun, dir string) {
			vars, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
			testutil.FailErr(t, "read variables", err)
			testutil.FailErr(t, "open question", mgr.Store.State.UpdateVars(t.Context(), run, dir, withPendingFeedback(vars, "decide", "Which path?")))
		}},
		{name: "paused run", transition: "critique", refused: policycode.WorkflowTransitionInactive, prepare: func(t *testing.T, mgr *workflow.RunManager, run *api.WorkflowRun, _ string) {
			_, err := mgr.Controls.Pause(t.Context(), run.ID, "hold")
			testutil.FailErr(t, "pause run", err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, sessions, dir := choiceTransitionsTestMgr(t)
			sess, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			run, err := mgr.Starts.StartHuman(t.Context(), sess.ID, api.StartWorkflowRunRequest{
				WorkflowID: "choice-transitions-fixture", WorkflowVersion: "1.0.0", Request: "Review the fixture and choose the next step.",
			})
			testutil.FailErr(t, "start run", err)
			if tc.prepare != nil {
				tc.prepare(t, mgr, run, dir)
			}
			left, err := leavePhase(t, rowsOf(t, mgr), sess.ID, tc.transition)
			if !tc.refused.IsZero() {
				workflowrowstest.RequireRefusal(t, err, tc.refused)
				if got := currentPhase(t, mgr, run.ID); got != "decide" {
					t.Fatalf("a refused exit left the phase for %s", got)
				}
				return
			}
			testutil.FailErr(t, "leave phase", err)
			if left.Other != tc.phase || currentPhase(t, mgr, run.ID) != tc.phase {
				t.Fatalf("result = %+v, want phase %s", left, tc.phase)
			}
		})
	}
}

// A phase with choices only has no next step: the refusal names the choices.
func TestAnExitWithoutAChoiceNamesTheOpenOnes(t *testing.T) {
	mgr, sessions, _ := choiceTransitionsTestMgr(t)
	sess, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	_, err = mgr.Starts.StartHuman(t.Context(), sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "choice-transitions-fixture", WorkflowVersion: "1.0.0", Request: "Review the fixture and choose the next step.",
	})
	testutil.FailErr(t, "start run", err)
	_, err = leavePhase(t, rowsOf(t, mgr), sess.ID, "")
	reject := workflowrowstest.Refusal(err)
	if reject == nil {
		t.Fatalf("exit without a choice = %v", err)
	}
	open, _ := reject.Data["open_transitions"].([]string)
	if !slices.Equal(open, []string{"deepen", "critique"}) || reject.Data["next_phase_open"] != false {
		t.Fatalf("%s: %+v", reject.Code, reject.Data)
	}
}

func withPendingFeedback(vars map[string]any, phaseID, prompt string) map[string]any {
	vars = runstate.CloneVars(vars)
	bucket, _ := vars["user_feedback"].(map[string]any)
	if bucket == nil {
		bucket = map[string]any{}
		vars["user_feedback"] = bucket
	}
	bucket[phaseID] = map[string]any{"pending": true, "prompt": prompt}
	return vars
}
