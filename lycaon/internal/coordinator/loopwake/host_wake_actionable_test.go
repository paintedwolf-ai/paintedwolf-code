package loopwake_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/pkg/api"
)

func idleImplementSessionState() surface.ImplementSessionState {
	return surface.ImplementSessionState{PendingOverlayIDs: []string{}}
}

func busyImplementSessionState() surface.ImplementSessionState {
	return surface.ImplementSessionState{WorkersInFlight: 1, PendingOverlayIDs: []string{}}
}

func TestHostWakeActionableImplementerBatchIdle(t *testing.T) {
	history := []api.Message{{
		Role:    api.MessageRoleAssistant,
		Content: `<task agent_type="implementer" job_id="job-4" state="complete"><summary>done</summary></task>`,
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID: "job-4",
			Status:   "complete",
		},
	}}
	if !loopwake.HostWakeActionableFromHistory(history, idleImplementSessionState()) {
		t.Fatal("expected actionable loop wake when implementer batch is idle")
	}
}

func TestHostWakeActionableImplementerMidBatchSkipped(t *testing.T) {
	history := []api.Message{{
		Role:    api.MessageRoleAssistant,
		Content: `<task agent_type="implementer" job_id="job-1" state="complete"><summary>done</summary></task>`,
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID: "job-1",
			Status:   "complete",
		},
	}}
	if loopwake.HostWakeActionableFromHistory(history, busyImplementSessionState()) {
		t.Fatal("expected skip when worker cycle is not idle")
	}
}

func TestHostWakeActionableRepoResearcherLoopWake(t *testing.T) {
	history := []api.Message{{
		Role:          api.MessageRoleAssistant,
		Content:       `<task agent_type="` + orchestration.ProfileRepoResearcher + `" job_id="job-2" state="complete"><summary>paths</summary></task>`,
		WorkerSummary: &api.WorkerSummaryMeta{Status: "complete"},
	}}
	if !loopwake.HostWakeActionableFromHistory(history, idleImplementSessionState()) {
		t.Fatal("expected actionable loop wake after repo-researcher")
	}
}

func TestHostWakeActionableClosedBatchNotActionable(t *testing.T) {
	if loopwake.HostWakeActionableFromHistory(nil, surface.ImplementSessionState{
		BatchPhase: batch.PhaseClosed,
	}) {
		t.Fatal("closed batch must not be actionable for scheduled wake")
	}
}

func TestHostWakeActionablePendingOverlayPromote(t *testing.T) {
	history := []api.Message{{
		Role:          api.MessageRoleAssistant,
		Content:       `<task agent_type="implementer" job_id="job-1" state="complete"><summary>done</summary></task>`,
		WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-1", Status: "complete"},
	}}
	state := surface.ImplementSessionState{PendingOverlayIDs: []string{"job-pending"}}
	if !loopwake.HostWakeActionableFromHistory(history, state) {
		t.Fatal("expected actionable wake while ledger reports pending overlay promote")
	}
}

func TestHostWakeDecisionTracksLiveWorkerState(t *testing.T) {
	stale := api.Message{WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "a", Status: api.WorkerSummaryStatusNeedsDecision}}
	closeout := api.Message{Role: api.MessageRoleAssistant, Visibility: api.MessageVisibilityTranscript, Kind: api.MessageKindCompletionReport}
	for _, history := range [][]api.Message{nil, {stale}, {stale, closeout}, {closeout}} {
		busy := busyImplementSessionState()
		if loopwake.HostWakeActionableFromHistory(history, busy) {
			t.Fatal("historical decision woke a busy sibling")
		}
		busy.WorkersAsking = 1
		if !loopwake.HostWakeActionableFromHistory(history, busy) {
			t.Fatal("live request lost behind compacted history or busy sibling")
		}
		busy.WorkerReadUnknown = true
		if loopwake.HostWakeActionableFromHistory(history, busy) {
			t.Fatal("unknown worker reading admitted a wake")
		}
	}
}

func TestHostWakeActionableIdleAfterCloseoutNotActionable(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "audit greenfield", Visibility: api.MessageVisibilityTranscript},
		{
			Role:          api.MessageRoleAssistant,
			Content:       `<task agent_type="repo-researcher" job_id="job-1" state="complete"><summary>done</summary></task>`,
			WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-1", Status: "complete"},
		},
		{
			Role:       api.MessageRoleAssistant,
			Kind:       api.MessageKindCompletionReport,
			Content:    "Greenfield report…",
			Visibility: api.MessageVisibilityTranscript,
			Grounding:  &api.CitationGrounding{Traced: true, CitedEvidence: []api.CitationGroundingCitedEvidence{{Path: "AGENTS.md"}}},
		},
	}
	if loopwake.HostWakeActionableFromHistory(history, idleImplementSessionState()) {
		t.Fatal("timer/loop wake after committed closeout with no newer worker must not be actionable")
	}
}

func TestHostWakeActionableNewWorkerAfterCloseoutActionable(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "another round", Visibility: api.MessageVisibilityTranscript},
		{
			Role:       api.MessageRoleAssistant,
			Kind:       api.MessageKindCompletionReport,
			Content:    "First report",
			Visibility: api.MessageVisibilityTranscript,
			Grounding:  &api.CitationGrounding{Traced: true},
		},
		{
			Role:          api.MessageRoleAssistant,
			Content:       `<task agent_type="repo-researcher" job_id="job-2" state="complete"><summary>more</summary></task>`,
			WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-2", Status: "complete"},
		},
	}
	if !loopwake.HostWakeActionableFromHistory(history, idleImplementSessionState()) {
		t.Fatal("expected actionable wake when a worker finished after the prior closeout")
	}
}

func TestHostWakeActionableTerminalWorkflowNotActionable(t *testing.T) {
	history := []api.Message{{
		Role:          api.MessageRoleAssistant,
		Content:       `<task agent_type="implementer" job_id="job-1" state="complete"><summary>done</summary></task>`,
		WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-1", Status: "complete"},
	}}
	fn := loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
		GetMessages: func(context.Context, string) ([]api.Message, error) { return history, nil },
		GetSession: func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: "sess"}, nil
		},
		ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
			return idleImplementSessionState()
		},
		ActiveRun: func(context.Context, string) (*api.WorkflowRun, error) {
			return nil, nil
		},
	})
	if fn(context.Background(), loopwake.HostWakeActionableInput{SessionID: "sess"}) == "" {
		t.Fatal("host-cycle must stop when the workflow run is gone")
	}
}

func TestHostWakeActionableTerminalWorkflowKeepsPendingOverlay(t *testing.T) {
	history := []api.Message{{
		Role:          api.MessageRoleAssistant,
		Content:       `<task agent_type="implementer" job_id="job-1" state="partial" merge_status="pending"><summary>partial</summary></task>`,
		WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-1", Status: "partial"},
	}}
	fn := loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
		GetMessages: func(context.Context, string) ([]api.Message, error) { return history, nil },
		GetSession: func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: "sess"}, nil
		},
		ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
			return surface.ImplementSessionState{PendingOverlayIDs: []string{"job-1"}}
		},
		ActiveRun: func(context.Context, string) (*api.WorkflowRun, error) {
			return nil, nil
		},
	})
	if fn(context.Background(), loopwake.HostWakeActionableInput{SessionID: "sess"}) != "" {
		t.Fatal("pending overlay must still wake after the run ends")
	}
}

func TestHostWakeActionableAgentNoteIsNotCloseout(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "audit greenfield", Visibility: api.MessageVisibilityTranscript},
		{
			Role:          api.MessageRoleAssistant,
			WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-1", Status: "complete"},
		},
		{
			Role:       api.MessageRoleAssistant,
			Kind:       api.MessageKindAgentNote,
			Content:    "A verified milestone",
			Visibility: api.MessageVisibilityTranscript,
			Grounding:  &api.CitationGrounding{Traced: true},
		},
	}
	if !loopwake.HostWakeActionableFromHistory(history, idleImplementSessionState()) {
		t.Fatal("an agent note must not suppress the later synthesis wake")
	}
}

func TestHostWakeActionableGroundingAloneIsNotCloseout(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "audit greenfield", Visibility: api.MessageVisibilityTranscript},
		{
			Role:       api.MessageRoleAssistant,
			Content:    "Grounded intermediate output",
			Visibility: api.MessageVisibilityTranscript,
			Grounding:  &api.CitationGrounding{Traced: true},
		},
	}
	if !loopwake.HostWakeActionableFromHistory(history, idleImplementSessionState()) {
		t.Fatal("grounding without completion-report state must not settle the intent")
	}
}

func TestHostWakeActionableCompletionKindSettlesWithoutInspectingGrounding(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "explain the repository", Visibility: api.MessageVisibilityTranscript},
		{
			Role:       api.MessageRoleAssistant,
			Kind:       api.MessageKindCompletionReport,
			Content:    "Repository overview",
			Visibility: api.MessageVisibilityTranscript,
		},
	}
	if loopwake.HostWakeActionableFromHistory(history, idleImplementSessionState()) {
		t.Fatal("the completion-report kind, not optional grounding shape, settles the intent")
	}
}

func TestToolStepReopensSettledIntentByStatus(t *testing.T) {
	user := api.Message{Role: api.MessageRoleUser, Visibility: api.MessageVisibilityTranscript}
	closeout := api.Message{
		Role: api.MessageRoleAssistant, Kind: api.MessageKindDraft,
		DraftStatus: api.DraftStatusCommitted, Visibility: api.MessageVisibilityTranscript,
	}
	for _, kind := range append(api.AllMessageKindValues(), "") {
		for _, status := range append(api.AllDraftStatusValues(), "") {
			for _, calls := range [][]api.ToolCall{nil, {{ID: "call"}}} {
				row := api.Message{
					Role: api.MessageRoleAssistant, Kind: kind, DraftStatus: status,
					Visibility: api.MessageVisibilityTranscript, ToolCalls: calls,
				}
				history := []api.Message{user, closeout, row}
				got := loopwake.HostWakeActionableFromHistory(history, idleImplementSessionState())
				if got != (status == api.DraftStatusStep) {
					t.Fatalf("kind=%q status=%q calls=%d: actionable=%v", kind, status, len(calls), got)
				}
			}
		}
	}
}

func TestHostWakeActionableObligationsOverrideStaleCloseout(t *testing.T) {
	// A committed closeout normally quiesces host wakes, but open workflow
	// obligations mean the run is not done — the wake stays actionable.
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "run the survey", Visibility: api.MessageVisibilityTranscript},
		{
			Role:       api.MessageRoleAssistant,
			Kind:       api.MessageKindCompletionReport,
			Content:    "Closeout report…",
			Visibility: api.MessageVisibilityTranscript,
			Grounding:  &api.CitationGrounding{Traced: true},
		},
	}
	fn := loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
		GetMessages: func(context.Context, string) ([]api.Message, error) { return history, nil },
		GetSession: func(context.Context, string) (*api.Session, error) {
			return &api.Session{ID: "sess"}, nil
		},
		ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
			return idleImplementSessionState()
		},
		ActiveRun: func(context.Context, string) (*api.WorkflowRun, error) {
			return &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning}, nil
		},
		WorkflowObligationsOpen: func(context.Context, string) bool { return true },
	})
	if fn(context.Background(), loopwake.HostWakeActionableInput{SessionID: "sess"}) != "" {
		t.Fatal("open workflow obligations must keep the host wake actionable past a stale closeout")
	}
}

// Every fact that makes a wake actionable presumes a request to serve; before
// the chat holds one, no wake opens a turn.
func TestHostWakeWithoutRequestIsNeverActionable(t *testing.T) {
	needsDecision := []api.Message{{Role: api.MessageRoleAssistant, WorkerSummary: &api.WorkerSummaryMeta{WorkerID: "job-1", Status: api.WorkerSummaryStatusNeedsDecision}}}
	running := &api.WorkflowRun{ID: "run", Status: api.WorkflowRunStatusRunning}
	for _, tc := range []struct {
		name        string
		history     []api.Message
		state       surface.ImplementSessionState
		obligations bool
		run         *api.WorkflowRun
	}{
		{name: "open workflow obligations", obligations: true, run: running},
		{name: "running workflow", run: running},
		{name: "pending overlay promote", state: surface.ImplementSessionState{PendingOverlayIDs: []string{"job-1"}}},
		{name: "worker needs a decision", history: needsDecision, state: surface.ImplementSessionState{WorkersAsking: 1}},
		{name: "decision outside retained history", state: surface.ImplementSessionState{WorkersAsking: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, hasRequest := range []bool{false, true} {
				actionable := loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
					GetMessages:             func(context.Context, string) ([]api.Message, error) { return tc.history, nil },
					GetSession:              func(context.Context, string) (*api.Session, error) { return &api.Session{ID: "chat"}, nil },
					ImplementSessionState:   func(context.Context, *api.Session) surface.ImplementSessionState { return tc.state },
					ActiveRun:               func(context.Context, string) (*api.WorkflowRun, error) { return tc.run, nil },
					WorkflowObligationsOpen: func(context.Context, string) bool { return tc.obligations },
					HasRequest: func(_ context.Context, _ string, history []api.Message) bool {
						if len(history) != len(tc.history) {
							t.Fatalf("request check read %d messages, want the chat's %d", len(history), len(tc.history))
						}
						return hasRequest
					},
				})(t.Context(), loopwake.HostWakeActionableInput{SessionID: "chat"})
				if (actionable == "") != hasRequest {
					t.Fatalf("with request=%v, actionable=%v", hasRequest, actionable)
				}
			}
		})
	}
}

func TestBuildHostWakeActionableAdvanceHeldPhase(t *testing.T) {
	in := loopwake.HostWakeActionableInput{
		SessionID: "sess",
		Wake:      anchor.PhaseAdvanced,
		Env:       anchor.Envelope{Vars: map[string]any{"advance_held_phase": "hunt"}},
	}
	for _, tc := range []struct {
		name   string
		run    *api.WorkflowRun
		runErr error
		want   api.WakeReason
	}{
		{
			name: "running in held phase is actionable",
			run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "hunt"},
			want: "",
		},
		{
			name: "already advanced to another phase is non-actionable",
			run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "triage"},
			want: api.WakeReasonNonActionable,
		},
		{
			name: "failed run is non-actionable",
			run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusFailed, CurrentPhase: "hunt"},
			want: api.WakeReasonNonActionable,
		},
		{
			name: "paused run is non-actionable",
			run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusPaused, CurrentPhase: "hunt"},
			want: api.WakeReasonNonActionable,
		},
		{
			name: "absent active run is non-actionable",
			run:  nil,
			want: api.WakeReasonNonActionable,
		},
		{
			name:   "active run lookup error returns lookup failed",
			runErr: errors.New("db unavailable"),
			want:   api.WakeReasonLookupFailed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn := loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
				ActiveRun: func(context.Context, string) (*api.WorkflowRun, error) { return tc.run, tc.runErr },
			})
			if got := fn(t.Context(), in); got != tc.want {
				t.Fatalf("HostWakeActionable(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}
