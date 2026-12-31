package presentation_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestComputeRunUIChoiceTransitions(t *testing.T) {
	mgr, sessStore, _ := choiceTransitionsTestMgr(t)
	ctx := context.Background()
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: "choice-transitions-fixture", WorkflowVersion: "1.0.0",
		Request: "Review the fixture and choose the next step.",
	})
	testutil.FailErr(t, "StartHuman", err)

	ui, err := mgr.Presentation.ComputeRunUI(ctx, run)
	testutil.FailErr(t, "ComputeRunUI", err)
	if ui == nil {
		t.Fatal("expected ui")
	}
	if len(ui.ChoiceTransitions) != 3 {
		t.Fatalf("choice_transitions len = %d want 3 (all human arms incl. side_quest)", len(ui.ChoiceTransitions))
	}
	want := []struct {
		id, label string
	}{
		{"deepen", "Deepen research"},
		{"critique", "Run critique"},
		{"side_quest", "Side quest"},
	}
	for i, w := range want {
		got := ui.ChoiceTransitions[i]
		if got.ID != w.id || got.Label != w.label || !got.Armed {
			t.Fatalf("[%d] = %+v want id=%q label=%q armed=true", i, got, w.id, w.label)
		}
	}
}

func TestComputeRunUIChoiceTransitionsOmitsCoordinatorOnly(t *testing.T) {
	mgr, sessStore, _ := choiceTransitionsTestMgr(t)
	ctx := context.Background()
	// Overlay a phase with a coordinator-only edge.
	m := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "choice-coord-only",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{
			ID:            "decide",
			ActivityLabel: "Choosing the next step",
			Transitions: []workflowdef.PhaseTransitionDef{
				{ID: "human_arm", To: "done", Actors: []string{workflowdef.TransitionActorHuman}, Label: "Human"},
				{ID: "coord_arm", To: "done", Actors: []string{workflowdef.TransitionActorCoordinator}, Label: "Coord only"},
			},
		}, {ID: "done", ActivityLabel: "Done", Terminal: true, CompleteWhen: "orchestration_complete"}},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{workflowdef.ManifestKey(m.ID, m.Version): m})
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{
		WorkflowID: m.ID, WorkflowVersion: m.Version,
	})
	testutil.FailErr(t, "StartHuman", err)
	ui, err := mgr.Presentation.ComputeRunUI(ctx, run)
	testutil.FailErr(t, "ComputeRunUI", err)
	if len(ui.ChoiceTransitions) != 1 || ui.ChoiceTransitions[0].ID != "human_arm" {
		t.Fatalf("choice_transitions = %+v want only human_arm", ui.ChoiceTransitions)
	}
}

// A stored question that lacks its choices still shows them.
func TestComputeRunUIOffersTheChoicesOfAStoredIntakeQuestion(t *testing.T) {
	mgr, sessStore, _ := choiceTransitionsTestMgr(t)
	ctx := t.Context()
	m := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "intake-choices",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{
			ID:            "size",
			ActivityLabel: "Sizing the change",
			Intake:        []string{"change_size"},
			CompleteWhen:  "gates_satisfied",
			Gates:         []string{"user_decision_received:change_size"},
			Next:          "done",
		}, {ID: "done", ActivityLabel: "Done", Terminal: true, CompleteWhen: "orchestration_complete"}},
	})
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{workflowdef.ManifestKey(m.ID, m.Version): m})
	sess, err := sessStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	run, err := mgr.Starts.StartHuman(ctx, sess.ID, api.StartWorkflowRunRequest{WorkflowID: m.ID, WorkflowVersion: m.Version})
	testutil.FailErr(t, "StartHuman", err)
	asked, err := mgr.Presentation.ComputeRunUI(ctx, run)
	testutil.FailErr(t, "ComputeRunUI", err)
	if asked.PendingFeedback == nil || len(asked.PendingFeedback.Options) == 0 {
		t.Fatalf("pending question = %+v, want choices", asked.PendingFeedback)
	}

	run, err = mgr.Vars.Stamp(ctx, run.ID, func(_ context.Context, _ *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		return runstate.SetDecisionPending(runstate.CloneAskVars(vars), "change_size", asked.PendingFeedback.Prompt, nil), true, nil
	})
	testutil.FailErr(t, "store the question without choices", err)
	ui, err := mgr.Presentation.ComputeRunUI(ctx, run)
	testutil.FailErr(t, "ComputeRunUI of the stored question", err)
	if ui.PendingFeedback == nil || !slices.Equal(ui.PendingFeedback.Options, asked.PendingFeedback.Options) {
		t.Fatalf("stored question = %+v, want the choices %v", ui.PendingFeedback, asked.PendingFeedback.Options)
	}
}
