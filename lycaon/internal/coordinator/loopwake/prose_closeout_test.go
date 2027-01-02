package loopwake_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHostWakeProseLifecycle(t *testing.T) {
	for _, status := range append(api.AllDraftStatusValues(), "") {
		t.Run(string(status), func(t *testing.T) {
			history := []api.Message{
				{Role: api.MessageRoleUser, Visibility: api.MessageVisibilityTranscript, Content: "Explain the selected source."},
				{Role: api.MessageRoleAssistant, Kind: api.MessageKindDraft, Visibility: api.MessageVisibilityTranscript, DraftStatus: status, Content: "A read-only explanation."},
			}
			want := status != api.DraftStatusCommitted
			if got := loopwake.HostWakeActionableFromHistory(history, idleImplementSessionState()); got != want {
				t.Fatalf("draft status %q actionable=%v, want %v", status, got, want)
			}
			for _, next := range []api.Message{
				{Role: api.MessageRoleUser, Visibility: api.MessageVisibilityTranscript, Content: "Explain another selection."},
				{Role: api.MessageRoleAssistant, WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "later-worker", Status: api.WorkerSummaryStatusComplete}},
			} {
				if !loopwake.HostWakeActionableFromHistory(append(history, next), idleImplementSessionState()) {
					t.Fatalf("new intent or worker evidence after %q was suppressed", status)
				}
			}
			if !loopwake.HostWakeActionableFromHistory(history, surface.ImplementSessionState{PendingOverlayIDs: []string{"pending"}}) {
				t.Fatalf("pending overlay after %q was suppressed", status)
			}
		})
	}
}

func TestHostWakeCommittedProseKeepsWorkflowObligations(t *testing.T) {
	history := []api.Message{{Role: api.MessageRoleAssistant, Kind: api.MessageKindDraft, Visibility: api.MessageVisibilityTranscript, DraftStatus: api.DraftStatusCommitted}}
	actionable := loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
		GetMessages:             func(context.Context, string) ([]api.Message, error) { return history, nil },
		WorkflowObligationsOpen: func(context.Context, string) (bool, error) { return true, nil },
	})
	if reason, _ := actionable(t.Context(), loopwake.HostWakeActionableInput{SessionID: "selection"}); reason != "" {
		t.Fatal("committed prose suppressed an outstanding workflow obligation")
	}
}

func TestExplicitPhaseEntryPromptAfterCommittedAnswer(t *testing.T) {
	active := api.WorkflowRun{ID: "run", CurrentPhase: "review", Revision: 8, Status: api.WorkflowRunStatusRunning}
	entry := &anchor.PhaseEntryPrompt{RunID: active.ID, PhaseID: active.CurrentPhase, EntryID: active.Revision}
	varsFor := func(phase string, entryID int64) map[string]any {
		return runstate.StampPhaseWake(nil, runstate.PhaseWakeRecord{
			Phase:   phase,
			EntryID: entryID,
			Kind:    runstate.PhaseWakeEntry,
		})
	}
	for _, tc := range []struct {
		name       string
		change     func(*api.WorkflowRun)
		vars       map[string]any
		legacyOnly bool
		want       api.WakeReason
	}{
		{name: "current committed entry", vars: varsFor("review", 8)},
		{
			name:   "valid visit after unrelated write",
			change: func(run *api.WorkflowRun) { run.Revision = 12 },
			vars:   varsFor("review", 8),
		},
		{
			name:   "superseded visit in same phase",
			change: func(run *api.WorkflowRun) { run.Revision = 9 },
			vars:   varsFor("review", 9),
			want:   api.WakeReasonNonActionable,
		},
		{name: "legacy fallback current revision", legacyOnly: true},
		{name: "legacy fallback superseded revision", change: func(run *api.WorkflowRun) { run.Revision++ }, legacyOnly: true, want: api.WakeReasonNonActionable},
		{name: "different phase", change: func(run *api.WorkflowRun) { run.CurrentPhase = "approve" }, vars: varsFor("approve", 9), want: api.WakeReasonNonActionable},
		{name: "replacement run", change: func(run *api.WorkflowRun) { run.ID = "replacement" }, vars: varsFor("review", 8), want: api.WakeReasonNonActionable},
		{name: "paused", change: func(run *api.WorkflowRun) { run.Status = api.WorkflowRunStatusPaused }, vars: varsFor("review", 8), want: api.WakeReasonNonActionable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := active
			if tc.change != nil {
				tc.change(&run)
			}
			deps := loopwake.HostWakeActionableDeps{
				GetMessages: func(context.Context, string) ([]api.Message, error) {
					return []api.Message{{Role: api.MessageRoleAssistant, Kind: api.MessageKindDraft, Visibility: api.MessageVisibilityTranscript, DraftStatus: api.DraftStatusCommitted}}, nil
				},
				ActiveRun: func(context.Context, string) (*api.WorkflowRun, error) { return &run, nil },
			}
			if !tc.legacyOnly {
				deps.ActiveRunVars = func(context.Context, string) (map[string]any, error) { return tc.vars, nil }
			}
			in := loopwake.HostWakeActionableInput{SessionID: "session", Wake: anchor.PhaseAdvanced, Env: anchor.Envelope{PhaseEntryPrompt: entry}}
			if got, _ := loopwake.BuildHostWakeActionable(deps)(t.Context(), in); got != tc.want {
				t.Fatalf("reason %q, want %q", got, tc.want)
			}
		})
	}
	in := loopwake.HostWakeActionableInput{SessionID: "session", Wake: anchor.PhaseAdvanced, Env: anchor.Envelope{PhaseEntryPrompt: entry}}
	deps := loopwake.HostWakeActionableDeps{}
	if got, _ := loopwake.BuildHostWakeActionable(deps)(t.Context(), in); got != api.WakeReasonLookupFailed {
		t.Fatalf("missing reader: %q", got)
	}
	deps.ActiveRun = func(context.Context, string) (*api.WorkflowRun, error) { return nil, errors.New("read failed") }
	if got, _ := loopwake.BuildHostWakeActionable(deps)(t.Context(), in); got != api.WakeReasonLookupFailed {
		t.Fatalf("failed read: %q", got)
	}
	deps.ActiveRun = func(context.Context, string) (*api.WorkflowRun, error) {
		run := active
		return &run, nil
	}
	deps.ActiveRunVars = func(context.Context, string) (map[string]any, error) { return nil, errors.New("vars read failed") }
	if got, _ := loopwake.BuildHostWakeActionable(deps)(t.Context(), in); got != api.WakeReasonLookupFailed {
		t.Fatalf("failed vars read: %q", got)
	}
	deps.ActiveRunVars = nil
	deps.ActiveRun = func(context.Context, string) (*api.WorkflowRun, error) { return nil, nil }
	if got, _ := loopwake.BuildHostWakeActionable(deps)(t.Context(), in); got != api.WakeReasonNonActionable {
		t.Fatalf("missing active run: %q", got)
	}
	deps.HasRequest = func(context.Context, string, []api.Message) bool { return false }
	if got, _ := loopwake.BuildHostWakeActionable(deps)(t.Context(), in); got != api.WakeReasonNoRequest {
		t.Fatalf("missing request: %q", got)
	}
}
