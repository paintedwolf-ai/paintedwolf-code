package workflow

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type childBindingFixture struct {
	mgr     *RunManager
	wfStore *runstate.Repository
	sess    *api.Session
	dir     string
}

func newChildBindingFixture(t *testing.T, manifests ...workflowdef.Manifest) *childBindingFixture {
	t.Helper()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "child-binding.db")
	sessStore := store.NewSQL(sqlDB)
	dir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	regMap := make(map[string]workflowdef.Manifest, len(manifests))
	for _, m := range manifests {
		fm := workflowdef.FinalizeManifest(m)
		regMap[workflowdef.ManifestKey(fm.ID, fm.Version)] = fm
	}
	wfStore := testRunStore(t, sqlDB)
	mgr := NewManager(wfStore, sessStore, workflowdef.NewRegistry(regMap), nil)
	setTestRegistry(t, mgr, nil, conditionstest.Dependencies())

	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	return &childBindingFixture{mgr: mgr, wfStore: wfStore, sess: sess, dir: dir}
}

func simpleChildManifest(id string) workflowdef.Manifest {
	return workflowdef.Manifest{
		ID:      id,
		Version: "1.0.0",
		Name:    "Child " + id,
		Phases:  []string{"work", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", ActivityLabel: "Work", Next: "done"},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
}

type failNthStartChild struct {
	runstate.StartsRepository
	failOn int
	calls  int
	err    error
}

func (f *failNthStartChild) StartChild(ctx context.Context, parent, child *api.WorkflowRun, mutation runstate.ChildStartMutation) error {
	f.calls++
	if f.failOn > 0 && f.calls >= f.failOn {
		return f.err
	}
	return f.StartsRepository.StartChild(ctx, parent, child, mutation)
}

func TestPhaseBCoordinatorChildDoesNotInheritPhaseACompleteOnPauseResume(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-ab-coord",
		Version:  "1.0.0",
		Name:     "Parent AB Coordinator",
		Phases:   []string{"phase_a", "phase_b", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "phase_a",
				ActivityLabel: "Phase A",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "phase_b",
			},
			{
				ID:            "phase_b",
				ActivityLabel: "Phase B",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerCoordinatorTool,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-ab-coord", WorkflowVersion: "1.0.0", Request: "ab coord",
	})
	testutil.FailErr(t, "start parent", err)

	// Phase A starts child X; complete child X -> parent advances to phase_b.
	childA, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child A", err)
	if childA == nil {
		t.Fatal("expected phase_a child run")
	}
	_, err = f.mgr.Phases.Advance(ctx, childA.ID)
	testutil.FailErr(t, "complete child A", err)

	got, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent in phase_b", err)
	if got.CurrentPhase != "phase_b" || got.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("parent after child A = (%q, %q), want (phase_b, running)", got.CurrentPhase, got.Status)
	}

	// Pause and resume in phase_b BEFORE coordinator invokes child X.
	_, err = f.mgr.Controls.Pause(ctx, parent.ID, "user pause in phase_b")
	testutil.FailErr(t, "pause in phase_b", err)
	resumed, err := f.mgr.Controls.Resume(ctx, parent.ID)
	testutil.FailErr(t, "resume in phase_b", err)

	if resumed.CurrentPhase != "phase_b" || resumed.Status != api.WorkflowRunStatusRunning {
		t.Fatalf("phase_b inherited phase_a child completion on resume: phase=%q status=%q", resumed.CurrentPhase, resumed.Status)
	}
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get vars in phase_b", err)
	if status, _ := runstate.DotPathString(vars, "child_run.status"); status != "" {
		t.Fatalf("phase_b child_run.status = %q, want empty", status)
	}
}

func TestPhaseBOnEnterStartFailureDoesNotPassOnPhaseAChild(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-ab-onenter",
		Version:  "1.0.0",
		Name:     "Parent AB OnEnter",
		Phases:   []string{"phase_a", "phase_b", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "phase_a",
				ActivityLabel: "Phase A",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "phase_b",
			},
			{
				ID:            "phase_b",
				ActivityLabel: "Phase B",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-y", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"), simpleChildManifest("child-y"))
	f.mgr.Children.Starts = &failNthStartChild{
		StartsRepository: f.mgr.Children.Starts,
		failOn:           2,
		err:              errors.New("child-y start failed"),
	}

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-ab-onenter", WorkflowVersion: "1.0.0", Request: "ab onenter",
	})
	testutil.FailErr(t, "start parent", err)

	childA, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child A", err)
	// Completing child A advances parent into phase_b, where StartChild for child-y fails.
	_, _ = f.mgr.Phases.Advance(ctx, childA.ID)

	got, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload parent in phase_b", err)
	if got.CurrentPhase != "phase_b" {
		t.Fatalf("parent phase = %q, want phase_b", got.CurrentPhase)
	}
	// Gate must remain CLOSED (must NOT pass on phase_a's completed child).
	if _, err := f.mgr.Phases.Advance(ctx, parent.ID); err == nil {
		t.Fatal("phase_b advanced on phase_a's completed child after phase_b start failed")
	}
}

func TestReenteredPhaseWithFailingSecondChildStartKeepsGateClosed(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-reenter-child",
		Version:  "1.0.0",
		Name:     "Parent Reenter Child",
		Phases:   []string{"execute", "review", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "execute",
				ActivityLabel: "Execute",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "review",
			},
			{
				ID:            "review",
				ActivityLabel: "Review",
				CompleteWhen:  "var_truthy:review_done",
				Transitions: []workflowdef.PhaseTransitionDef{{
					ID: "rework", Label: "Rework", To: "execute", Actors: []string{workflowdef.TransitionActorHuman},
				}},
				Next: "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))
	startErr := errors.New("second execute child start failed")
	f.mgr.Children.Starts = &failNthStartChild{
		StartsRepository: f.mgr.Children.Starts,
		failOn:           2,
		err:              startErr,
	}

	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-reenter-child", WorkflowVersion: "1.0.0", Request: "reenter execute",
	})
	testutil.FailErr(t, "start parent", err)
	child1, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get first child", err)
	_, err = f.mgr.Phases.Advance(ctx, child1.ID)
	testutil.FailErr(t, "complete first child", err)

	// Re-enter execute; second StartChild fails.
	_, err = f.mgr.Phases.FireTransition(ctx, parent.ID, "rework", workflowdef.TransitionActorHuman)
	if !errors.Is(err, startErr) {
		t.Fatalf("rework entry err = %v, want %v", err, startErr)
	}
	if _, err := f.mgr.Phases.Advance(ctx, parent.ID); err == nil {
		t.Fatal("re-entered execute advanced on first visit's completed child")
	}
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get vars after failed rework start", err)
	execDef, _ := workflowdef.FinalizeManifest(parentManifest).PhaseByID("execute")
	if !workflowphases.NeedsPhaseEnterChildInvoke(execDef, vars) {
		t.Fatal("expected NeedsPhaseEnterChildInvoke true after failed rework start")
	}
}

func TestFailedChildInPhaseADoesNotFailPhaseB(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:      "parent-failed-a-to-b",
		Version: "1.0.0",
		Name:    "Parent Failed A To B",
		Phases:  []string{"phase_a", "phase_b", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "phase_a",
				ActivityLabel: "Phase A",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				Gates:         []string{"child_run_complete"},
				Transitions: []workflowdef.PhaseTransitionDef{{
					ID: "skip_to_b", Label: "Skip", To: "phase_b", Actors: []string{workflowdef.TransitionActorHuman},
				}},
				Next: "phase_b",
			},
			{
				ID:            "phase_b",
				ActivityLabel: "Phase B",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerCoordinatorTool,
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))
	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-failed-a-to-b", WorkflowVersion: "1.0.0", Request: "failed a to b",
	})
	testutil.FailErr(t, "start parent", err)
	childA, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child A", err)
	_, err = f.mgr.Controls.Fail(ctx, childA.ID, api.WorkflowFailure{Code: "boom", Message: "failed in A"})
	testutil.FailErr(t, "fail child A", err)

	_, err = f.mgr.Phases.FireTransition(ctx, parent.ID, "skip_to_b", workflowdef.TransitionActorHuman)
	testutil.FailErr(t, "transition to phase_b", err)

	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get phase_b vars", err)
	ok, err := f.mgr.Phases.Registry.Evaluate("child_run_failed", conditions.EvalContext{
		Ctx: ctx, WorkflowRunID: parent.ID, Vars: vars,
	})
	testutil.FailErr(t, "evaluate child_run_failed in phase_b", err)
	if ok {
		t.Fatal("child_run_failed was true in phase_b from phase_a's failed child")
	}
}

func TestRecoverTerminalChildrenTakesOverLegacy102PausedParentWithoutChildID(t *testing.T) {
	ctx := t.Context()
	parentManifest := workflowdef.Manifest{
		ID:       "parent-legacy-102",
		Version:  "1.0.0",
		Name:     "Parent Legacy 102",
		Phases:   []string{"execute", "done"},
		Controls: workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
		PhaseDefs: []workflowdef.PhaseDef{
			{
				ID:            "execute",
				ActivityLabel: "Execute",
				InvokeWorkflow: &workflowdef.InvokeWorkflowSpec{
					WorkflowID: "child-x", Version: "1.0.0", Blueprint: workflowdef.ChildBlueprintNone,
				},
				InvokeTrigger: workflowdef.InvokeTriggerPhaseEnter,
				CompleteWhen:  "gates_satisfied",
				Gates:         []string{"child_run_complete"},
				Next:          "done",
			},
			{ID: "done", ActivityLabel: "Done", Terminal: true},
		},
	}
	f := newChildBindingFixture(t, parentManifest, simpleChildManifest("child-x"))
	parent, err := f.mgr.Starts.StartHuman(ctx, f.sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "parent-legacy-102", WorkflowVersion: "1.0.0", Request: "legacy 1.0.2",
	})
	testutil.FailErr(t, "start parent", err)
	child, err := f.wfStore.Runs.LatestChildByParentRunID(ctx, parent.ID)
	testutil.FailErr(t, "get child", err)

	// Simulate a 1.0.2-saved run: parent is paused_on_child with no child_run.id in vars,
	// and its child completed before parent reconciliation ran.
	vars, err := f.wfStore.Runs.GetScaffoldVars(ctx, parent.ID)
	testutil.FailErr(t, "get parent vars", err)
	delete(vars, "child_run")
	_, err = f.mgr.Vars.Set(ctx, parent.ID, vars)
	testutil.FailErr(t, "strip child_run from 1.0.2 parent", err)

	now := time.Now().UTC()
	child.Status = api.WorkflowRunStatusComplete
	child.CurrentPhase = "done"
	child.CompletedAt = &now
	child.UpdatedAt = now
	testutil.FailErr(t, "mark child complete directly", f.wfStore.State.Update(ctx, child))

	testutil.FailErr(t, "RecoverTerminalChildren", f.mgr.Children.RecoverTerminalChildren(ctx))

	got, err := f.wfStore.Runs.Get(ctx, parent.ID)
	testutil.FailErr(t, "reload recovered 1.0.2 parent", err)
	if got.CurrentPhase != "done" || got.Status != api.WorkflowRunStatusComplete {
		t.Fatalf("recovered 1.0.2 parent = (%q, %q), want (done, complete)", got.CurrentPhase, got.Status)
	}
}
