package blueprints

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBuildBlueprintTranscriptMetaAwaitingApproval(t *testing.T) {
	run := &api.WorkflowRun{CurrentPhase: "approve"}
	proposal := &api.Blueprint{
		Path:    settingsoverlay.Rel("blueprints/p1.md"),
		Title:   "Feature",
		Status:  api.BlueprintStatusDraft,
		Version: 3,
	}
	meta := buildBlueprintTranscriptMeta(run, workflowdef.PhaseDef{ID: "approve"}, proposal, true, false)
	if meta.Status != api.BlueprintTranscriptStatusAwaitingApproval {
		t.Fatalf("status = %q", meta.Status)
	}
	if meta.Phase != api.BlueprintCardPhaseReady || !meta.ShowActions {
		t.Fatalf("meta = %+v", meta)
	}
	if !meta.CanApprove {
		t.Fatal("CanApprove must follow awaiting approval only")
	}
}
func TestBuildBlueprintTranscriptMetaEndedRunRecordsTheDecision(t *testing.T) {
	proposal := &api.Blueprint{
		Path:    settingsoverlay.Rel("blueprints/p1.md"),
		Title:   "Feature",
		Status:  api.BlueprintStatusDraft,
		Version: 3,
	}

	rejected := buildBlueprintTranscriptMeta(
		&api.WorkflowRun{CurrentPhase: "approve", Status: api.WorkflowRunStatusCanceled},
		workflowdef.PhaseDef{ID: "approve"}, proposal, true, false,
	)
	if rejected.Status != api.BlueprintTranscriptStatusRejected {
		t.Fatalf("status = %q want rejected", rejected.Status)
	}
	if rejected.Phase != api.BlueprintCardPhaseRejected || rejected.PhaseLabel != "Rejected" {
		t.Fatalf("meta = %+v", rejected)
	}
	// Scaffold vars can still say the phase was awaiting when the run was cut.
	if rejected.CanApprove || rejected.ShowActions {
		t.Fatalf("ended run must not offer approval: %+v", rejected)
	}
	if !rejected.Collapsed {
		t.Fatal("a decided row collapses to its record")
	}

	superseded := buildBlueprintTranscriptMeta(
		&api.WorkflowRun{
			CurrentPhase: "approve",
			Status:       api.WorkflowRunStatusCanceled,
			PauseReason:  runstate.ExitReasonSupersededByWorkflowStart,
		},
		workflowdef.PhaseDef{ID: "approve"}, proposal, true, false,
	)
	if superseded.Status != api.BlueprintTranscriptStatusSuperseded {
		t.Fatalf("status = %q want superseded", superseded.Status)
	}
	if superseded.PhaseLabel != "Superseded" {
		t.Fatalf("phase label = %q", superseded.PhaseLabel)
	}

	// An approved blueprint keeps its approval record whatever ended the run.
	approved := *proposal
	approved.Status = api.BlueprintStatusImplementing
	done := buildBlueprintTranscriptMeta(
		&api.WorkflowRun{CurrentPhase: "execute", Status: api.WorkflowRunStatusCanceled},
		workflowdef.PhaseDef{ID: "execute", Role: workflowdef.PhaseRoleBuild}, &approved, false, false,
	)
	if done.Status != api.BlueprintTranscriptStatusApproved {
		t.Fatalf("status = %q want approved", done.Status)
	}
	if done.Phase != api.BlueprintCardPhaseBuilding {
		t.Fatalf("phase = %q", done.Phase)
	}
}

// Every shipped phase projects onto the card through its declarations: the
// activity label names the progress, a draft role drafts, a build role builds,
// a terminal phase is done, and a phase with no role is unknown.
func TestBlueprintCardFollowsDeclaredPhase(t *testing.T) {
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "workflowdef.RegistryFromDirs failed", err)
	proposal := &api.Blueprint{Path: settingsoverlay.Rel("blueprints/p1.md"), Status: api.BlueprintStatusDraft}
	for key, m := range reg.All() {
		for _, def := range m.PhaseDefs {
			meta := buildBlueprintTranscriptMeta(&api.WorkflowRun{CurrentPhase: def.ID}, def, proposal, false, false)
			want, collapsed := api.BlueprintCardPhaseUnknown, false
			switch {
			case def.Role == workflowdef.PhaseRoleBuild:
				want, collapsed = api.BlueprintCardPhaseBuilding, true
			case def.Terminal:
				want, collapsed = api.BlueprintCardPhaseApproved, true
			case def.Role == workflowdef.PhaseRoleDraft:
				want = api.BlueprintCardPhaseDrafting
			}
			if meta.Phase != want || meta.PhaseLabel != def.ActivityLabel || meta.Collapsed != collapsed {
				t.Fatalf("%s phase %s: meta = %+v, want card phase %q", key, def.ID, meta, want)
			}
		}
	}
}

type failingRetargetBindings struct {
	runstate.BlueprintsRepository
	sessions []string
}

func (f failingRetargetBindings) RelocateBlueprintPath(context.Context, string, string, string) ([]string, error) {
	return f.sessions, nil
}

type failingRetargetTranscriptStore struct {
	updateErr error
}

func (failingRetargetTranscriptStore) GetMessages(context.Context, string) ([]api.Message, error) {
	return []api.Message{{
		ID:   "msg-1",
		Kind: api.MessageKindBlueprint,
		Blueprint: &api.BlueprintMeta{
			BlueprintPath: ".paintedwolf/blueprints/old.md",
		},
	}}, nil
}

func (f failingRetargetTranscriptStore) UpdateMessage(context.Context, string, string, api.Message) (api.Message, error) {
	return api.Message{}, f.updateErr
}

type noopRetargetRuns struct {
	runstate.RunsRepository
}

func (noopRetargetRuns) ActiveByProjectForBlueprint(context.Context, string, string) (*api.WorkflowRun, error) {
	return nil, nil
}

func TestRebindBlueprintPathPropagatesTranscriptUpdateError(t *testing.T) {
	wantErr := errors.New("transcript update failed")
	svc := &Service{
		Runs:            noopRetargetRuns{},
		Bindings:        failingRetargetBindings{sessions: []string{"sess-1"}},
		TranscriptStore: failingRetargetTranscriptStore{updateErr: wantErr},
	}
	err := svc.RebindBlueprintPath(context.Background(), "proj-1", ".paintedwolf/blueprints/old.md", ".paintedwolf/blueprints/new.md")
	if !errors.Is(err, wantErr) {
		t.Fatalf("RebindBlueprintPath error = %v, want %v", err, wantErr)
	}
}
