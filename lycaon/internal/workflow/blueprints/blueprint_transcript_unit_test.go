package blueprints

import (
	"context"
	"errors"
	"log/slog"
	"sync"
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
	err      error
}

func (f failingRetargetBindings) RelocateBlueprintPath(context.Context, string, string, string) ([]string, error) {
	if f.err != nil {
		return nil, f.err
	}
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

func (f failingRetargetTranscriptStore) ChangeMessage(context.Context, string, string, func(*api.Message) (bool, error)) (api.Message, bool, error) {
	return api.Message{}, false, f.updateErr
}

type noopRetargetRuns struct {
	runstate.RunsRepository
}

func (noopRetargetRuns) ActiveByProjectForBlueprint(context.Context, string, string) (*api.WorkflowRun, error) {
	return nil, nil
}

type captureSlogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureSlogHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureSlogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}

func (h *captureSlogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureSlogHandler) WithGroup(string) slog.Handler      { return h }

func TestRebindBlueprintPathPropagatesBindingRelocationError(t *testing.T) {
	wantErr := errors.New("relocate bindings failed")
	svc := &Service{
		Runs:     noopRetargetRuns{},
		Bindings: failingRetargetBindings{err: wantErr},
	}
	err := svc.RebindBlueprintPath(context.Background(), "proj-1", ".paintedwolf/blueprints/old.md", ".paintedwolf/blueprints/new.md")
	if !errors.Is(err, wantErr) {
		t.Fatalf("RebindBlueprintPath error = %v, want %v", err, wantErr)
	}
}

func TestRebindBlueprintPathLogsTranscriptUpdateFailureWithoutFailingMove(t *testing.T) {
	wantErr := errors.New("transcript update failed")
	from := ".paintedwolf/blueprints/old.md"
	to := ".paintedwolf/blueprints/new.md"

	handler := &captureSlogHandler{}
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	svc := &Service{
		Runs:            noopRetargetRuns{},
		Bindings:        failingRetargetBindings{sessions: []string{"sess-1"}},
		TranscriptStore: failingRetargetTranscriptStore{updateErr: wantErr},
	}
	if err := svc.RebindBlueprintPath(context.Background(), "proj-1", from, to); err != nil {
		t.Fatalf("RebindBlueprintPath error = %v, want nil", err)
	}

	handler.mu.Lock()
	defer handler.mu.Unlock()
	if len(handler.records) != 1 {
		t.Fatalf("logged %d records, want 1", len(handler.records))
	}
	attrs := map[string]any{}
	handler.records[0].Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	if attrs["session_id"] != "sess-1" {
		t.Fatalf("log session_id = %v, want sess-1", attrs["session_id"])
	}
	if attrs["from"] != from {
		t.Fatalf("log from = %v, want %q", attrs["from"], from)
	}
	if attrs["to"] != to {
		t.Fatalf("log to = %v, want %q", attrs["to"], to)
	}
	loggedErr, _ := attrs["error"].(error)
	if !errors.Is(loggedErr, wantErr) {
		t.Fatalf("log error = %v, want %v", attrs["error"], wantErr)
	}
}
