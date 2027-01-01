package runtime_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowgates "github.com/lycaon/lycaon/internal/workflow/gates"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"
	"github.com/lycaon/lycaon/pkg/api"
)

func newCloseoutGateHarness(t *testing.T) (*workflow.RunManager, *api.Session, *api.WorkflowRun) {
	t.Helper()
	ctx := context.Background()
	sqlDB := testdbfixture.Open(t, "closeout-gate.db")

	sessionStore := store.NewSQL(sqlDB)
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{
		Posture: api.SessionPostureSpec,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "sessionStore.Create", err)

	manifestRegistry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	mgr := workflow.NewManager(workflowpersistence.New(sqlDB), sessionStore, manifestRegistry, nil)
	workflowtest.WireBlueprintDeps(mgr, dir)

	// plan@ research declares gated closeout with research_satisfied.
	run, err := startRun(ctx, mgr, sess.ID, "plan", "1.0.1")
	testutil.FailErr(t, "start plan run", err)
	if run.CurrentPhase != "research" {
		t.Fatalf("phase = %q want research", run.CurrentPhase)
	}
	return mgr, sess, run
}

func TestActiveCloseoutGateStateReportsOpenLeaves(t *testing.T) {
	mgr, sess, run := newCloseoutGateHarness(t)
	ctx := context.Background()

	state, stateErr := mgr.Policy.ActiveCloseoutGateState(ctx, sess.ID)
	testutil.FailErr(t, "read closeout gates", stateErr)
	if !state.Gated || state.Phase != "research" {
		t.Fatalf("state = %+v want gated research", state)
	}
	if len(state.OpenLeaves) != 1 || state.OpenLeaves[0] != "research_satisfied" {
		t.Fatalf("open leaves = %v want [research_satisfied]", state.OpenLeaves)
	}

	// A satisfied gate clears the state without leaving the phase.
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars = runstate.SetGateSatisfied(vars, "research_satisfied", true)
	testutil.FailErr(t, "UpdateVars", mgr.Store.State.UpdateVars(ctx, run, "", vars))
	if state, err := mgr.Policy.ActiveCloseoutGateState(ctx, sess.ID); err != nil || state.Gated {
		t.Fatalf("state = %+v want cleared after the gate stamped", state)
	}
}

func TestSnapshotsProjectIncludesChosenPhaseGates(t *testing.T) {
	mgr, _, run := newCloseoutGateHarness(t)
	ctx := context.Background()
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "choice-gates",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:           "start",
				CompleteWhen: "gates_satisfied",
				Next:         "done",
				Transitions:  []workflowdef.PhaseTransitionDef{{ID: "go_chosen", To: "chosen"}},
			},
			{
				ID:           "chosen",
				CompleteWhen: "gates_satisfied",
				Gates:        []string{"research_satisfied"},
				Next:         "done",
			},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	chosenRun := *run
	chosenRun.CurrentPhase = "chosen"
	snap := mgr.Snapshots.Project(ctx, &chosenRun, manifest, map[string]any{})
	var found bool
	for _, row := range snap.Phases {
		if row.ID == "chosen" {
			found = true
			if len(row.Gates) != 1 || row.Gates[0].ID != "research_satisfied" {
				t.Fatalf("chosen phase gates = %+v, want [research_satisfied]", row.Gates)
			}
		}
	}
	if !found {
		t.Fatalf("chosen phase omitted from snapshot phases: %+v", snap.Phases)
	}
	if snap.PhaseExit == nil || len(snap.PhaseExit.OpenGates) != 1 || snap.PhaseExit.OpenGates[0] != "research_satisfied" {
		t.Fatalf("chosen phase PhaseExit = %+v, want open gate research_satisfied", snap.PhaseExit)
	}
}

// The exit says that the run stays in its phase exactly when advancing leads
// back there, which the run decides: a child run leaves where a root run stays.
func TestPhaseExitRepeatsWhereTheRunReturns(t *testing.T) {
	mgr, _, run := newCloseoutGateHarness(t)
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "returning", Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "ahead", CompleteWhen: "gates_satisfied", Next: "by_next", Transitions: []workflowdef.PhaseTransitionDef{{ID: "loop", To: "by_loop"}}},
			{ID: "by_next", CompleteWhen: "gates_satisfied", Next: "by_next", ChildNext: "done"},
			{ID: "by_loop", CompleteWhen: "gates_satisfied", LoopExit: workflowdef.LoopExitSelf, Next: "done"},
			{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
		},
	})
	parentID := "parent-run"
	for _, tc := range []struct {
		phase  string
		parent *string
		want   bool
	}{
		{phase: "ahead"}, {phase: "by_next", want: true}, {phase: "by_next", parent: &parentID}, {phase: "by_loop", want: true}, {phase: "done"},
	} {
		at := *run
		at.CurrentPhase, at.ParentRunID = tc.phase, tc.parent
		snap := mgr.Snapshots.Project(t.Context(), &at, manifest, map[string]any{})
		if snap.PhaseExit == nil || snap.PhaseExit.Repeats != tc.want {
			t.Fatalf("phase %s, child %v: exit = %+v, want repeats %v", tc.phase, tc.parent != nil, snap.PhaseExit, tc.want)
		}
	}
}

func TestActiveCloseoutGateStateClearedByPendingUserInput(t *testing.T) {
	mgr, sess, run := newCloseoutGateHarness(t)
	ctx := context.Background()

	// A pending coordinator→human wait means the run is parked, not stalled.
	vars, err := mgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars = runstate.SetFeedbackPending(vars, "ask-test", "Which direction?")
	testutil.FailErr(t, "UpdateVars", mgr.Store.State.UpdateVars(ctx, run, "", vars))
	if state, err := mgr.Policy.ActiveCloseoutGateState(ctx, sess.ID); err != nil || state.Gated {
		t.Fatalf("state = %+v want cleared while an ask is pending", state)
	}
}

func TestReviewPhaseRequiresStructuredCompletion(t *testing.T) {
	mgr, sess, run := newCloseoutGateHarness(t)
	run.CurrentPhase = "review"
	testutil.FailErr(t, "enter review fixture", runstatetest.Save(t.Context(), mgr.Store, run))
	var incomplete *workflowfacts.IncompleteCloseoutError
	if err := mgr.Policy.AssertSessionCompletion(t.Context(), sess.ID); !errors.As(err, &incomplete) {
		t.Fatalf("review completion=%v", err)
	}
	if incomplete.State.Phase != "review" {
		t.Fatalf("phase=%s", incomplete.State.Phase)
	}
}

type unavailableCloseoutRuns struct {
	runstate.RunsRepository
	failure error
	atVars  bool
}

func (r unavailableCloseoutRuns) ActiveBySession(ctx context.Context, id string) (*api.WorkflowRun, error) {
	if !r.atVars {
		return nil, r.failure
	}
	return r.RunsRepository.ActiveBySession(ctx, id)
}
func (r unavailableCloseoutRuns) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	return nil, r.failure
}

type unavailableCloseoutGates struct{ failure error }

func (g unavailableCloseoutGates) PhaseGateMet(context.Context, workflowdef.Manifest, *api.WorkflowRun, map[string]any) (bool, workflowgates.GateCheckResult, error) {
	return false, workflowgates.GateCheckResult{}, g.failure
}

func (g unavailableCloseoutGates) GateLeaves(_ context.Context, _ workflowdef.PhaseDef, _ *api.WorkflowRun, _ map[string]any, names []string) []workflowgates.GateLeaf {
	leaves := make([]workflowgates.GateLeaf, 0, len(names))
	for _, name := range names {
		leaves = append(leaves, workflowgates.GateLeaf{Name: name, Err: g.failure})
	}
	return leaves
}

func TestCompletionStateErrorsNeverAuthorizeCloseout(t *testing.T) {
	for _, at := range []string{"run", "vars", "gates", "phase"} {
		t.Run(at, func(t *testing.T) {
			mgr, sess, run := newCloseoutGateHarness(t)
			failure := errors.New("completion ledger unavailable")
			switch at {
			case "run", "vars":
				mgr.Policy.Runs = unavailableCloseoutRuns{RunsRepository: mgr.Store.Runs, failure: failure, atVars: at == "vars"}
			case "gates":
				mgr.Policy.Gates = unavailableCloseoutGates{failure: failure}
			case "phase":
				run.CurrentPhase = "missing"
				testutil.FailErr(t, "set unavailable phase", runstatetest.Save(t.Context(), mgr.Store, run))
			}
			err := mgr.Policy.AssertSessionCompletion(t.Context(), sess.ID)
			if err == nil || at != "phase" && !errors.Is(err, failure) {
				t.Fatalf("completion error=%v", err)
			}
		})
	}
}
