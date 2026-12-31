package loopwake_test

import (
	"cmp"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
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
		busy.WorkersUnread = errors.New("workers cannot be read")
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
	if reason, _ := fn(context.Background(), loopwake.HostWakeActionableInput{SessionID: "sess"}); reason == "" {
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
	if reason, _ := fn(context.Background(), loopwake.HostWakeActionableInput{SessionID: "sess"}); reason != "" {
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
		WorkflowObligationsOpen: func(context.Context, string) (bool, error) { return true, nil },
	})
	if reason, _ := fn(context.Background(), loopwake.HostWakeActionableInput{SessionID: "sess"}); reason != "" {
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
				actionable, err := loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
					GetMessages:             func(context.Context, string) ([]api.Message, error) { return tc.history, nil },
					GetSession:              func(context.Context, string) (*api.Session, error) { return &api.Session{ID: "chat"}, nil },
					ImplementSessionState:   func(context.Context, *api.Session) surface.ImplementSessionState { return tc.state },
					ActiveRun:               func(context.Context, string) (*api.WorkflowRun, error) { return tc.run, nil },
					WorkflowObligationsOpen: func(context.Context, string) (bool, error) { return tc.obligations, nil },
					HasRequest: func(_ context.Context, _ string, history []api.Message) bool {
						if len(history) != len(tc.history) {
							t.Fatalf("request check read %d messages, want the chat's %d", len(history), len(tc.history))
						}
						return hasRequest
					},
				})(t.Context(), loopwake.HostWakeActionableInput{SessionID: "chat"})
				if err != nil || (actionable == "") != hasRequest {
					t.Fatalf("with request=%v, actionable=%v, %v", hasRequest, actionable, err)
				}
			}
		})
	}
}

func TestBuildHostWakeActionableAdvanceHeldPhase(t *testing.T) {
	in := loopwake.HostWakeActionableInput{
		SessionID: "sess",
		Wake:      anchor.PhaseAdvanced,
		Env: anchor.Envelope{
			AdvanceHeld: &anchor.PhaseEntryPrompt{RunID: "run-1", PhaseID: "hunt", EntryID: 3},
			Vars:        map[string]any{"advance_held": true, "advance_held_phase": "hunt"},
		},
	}
	varsFor := func(phase string, entryID int64) map[string]any {
		return runstate.StampPhaseWake(nil, runstate.PhaseWakeRecord{
			Phase:   phase,
			EntryID: entryID,
			Kind:    runstate.PhaseWakeEntry,
		})
	}
	for _, tc := range []struct {
		name    string
		run     *api.WorkflowRun
		vars    map[string]any
		runErr  error
		varsErr error
		want    api.WakeReason
	}{
		{
			name: "running in held phase and committed entry is actionable",
			run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "hunt", Revision: 3},
			vars: varsFor("hunt", 3),
			want: "",
		},
		{
			name: "unrelated write bumping revision keeps committed entry actionable",
			run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "hunt", Revision: 7},
			vars: varsFor("hunt", 3),
			want: "",
		},
		{
			name: "different run in same phase is non-actionable",
			run:  &api.WorkflowRun{ID: "run-2", Status: api.WorkflowRunStatusRunning, CurrentPhase: "hunt", Revision: 3},
			vars: varsFor("hunt", 3),
			want: api.WakeReasonNonActionable,
		},
		{
			name: "same run second visit of same phase is non-actionable",
			run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "hunt", Revision: 5},
			vars: varsFor("hunt", 5),
			want: api.WakeReasonNonActionable,
		},
		{
			name: "already advanced to another phase is non-actionable",
			run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "triage", Revision: 4},
			vars: varsFor("triage", 4),
			want: api.WakeReasonNonActionable,
		},
		{
			name: "failed run is non-actionable",
			run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusFailed, CurrentPhase: "hunt", Revision: 3},
			vars: varsFor("hunt", 3),
			want: api.WakeReasonNonActionable,
		},
		{
			name: "paused run is non-actionable",
			run:  &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusPaused, CurrentPhase: "hunt", Revision: 3},
			vars: varsFor("hunt", 3),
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
		{
			name:    "active run vars lookup error returns lookup failed",
			run:     &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "hunt", Revision: 3},
			varsErr: errors.New("vars unavailable"),
			want:    api.WakeReasonLookupFailed,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fn := loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
				ActiveRun:     func(context.Context, string) (*api.WorkflowRun, error) { return tc.run, tc.runErr },
				ActiveRunVars: func(context.Context, string) (map[string]any, error) { return tc.vars, tc.varsErr },
			})
			if got, err := fn(t.Context(), in); got != tc.want || !errors.Is(err, cmp.Or(tc.runErr, tc.varsErr)) {
				t.Fatalf("HostWakeActionable(%s) = (%q, %v), want (%q, %v)", tc.name, got, err, tc.want, cmp.Or(tc.runErr, tc.varsErr))
			}
		})
	}
	for _, incomplete := range []*anchor.PhaseEntryPrompt{
		{RunID: "run-1", PhaseID: "", EntryID: 3},
		{RunID: "run-1", PhaseID: "hunt", EntryID: 0},
		{RunID: "", PhaseID: "hunt", EntryID: 3},
	} {
		fn := loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
			ActiveRun: func(context.Context, string) (*api.WorkflowRun, error) {
				return &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "hunt", Revision: 3}, nil
			},
		})
		badIn := loopwake.HostWakeActionableInput{
			SessionID: "sess",
			Wake:      anchor.PhaseAdvanced,
			Env:       anchor.Envelope{AdvanceHeld: incomplete, Vars: map[string]any{"advance_held": true}},
		}
		if got, err := fn(t.Context(), badIn); err != nil || got != api.WakeReasonNonActionable {
			t.Fatalf("incomplete AdvanceHeld %+v actionable = (%q, %v), want non-actionable", incomplete, got, err)
		}
	}
}

type stubActiveRunSource struct {
	active func(context.Context, string) (*api.WorkflowRun, error)
	vars   func(context.Context, string) (map[string]any, error)
}

func (s stubActiveRunSource) ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	return s.active(ctx, sessionID)
}

func (s stubActiveRunSource) GetScaffoldVars(ctx context.Context, runID string) (map[string]any, error) {
	if s.vars != nil {
		return s.vars(ctx, runID)
	}
	return nil, nil
}

type noOpApproval struct{}

func (noOpApproval) HumanApprovalAwaiting(context.Context, string) (bool, error) { return false, nil }

type noOpObligation struct{}

func (noOpObligation) HostObligationHeld(context.Context, string) (bool, error) { return false, nil }
func (noOpObligation) HostObligationHoldKinds(context.Context, string) []string { return nil }

func TestPhaseAdvancedWakeRetriesOnLookupFailureAndDeliversTurn(t *testing.T) {
	loop := loopwake.NewLoopEngine()
	var (
		mu                  sync.Mutex
		admissionRunCalls   int
		actionableRunCalls  int
		actionableVarsCalls int
		deliveries          int
		gotPhase            string
		turnDone            = make(chan struct{})
	)
	runningRun := &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "hunt", Revision: 3}
	stampedVars := runstate.StampPhaseWake(nil, runstate.PhaseWakeRecord{
		EntryID: 3, Kind: runstate.PhaseWakeEntry, Phase: "hunt", WakeOwed: true,
	})
	admissionActiveRun := func(_ context.Context, _ string) (*api.WorkflowRun, error) {
		mu.Lock()
		admissionRunCalls++
		call := admissionRunCalls
		mu.Unlock()
		if call == 1 {
			return nil, errors.New("transient admission workflow store read failure")
		}
		return runningRun, nil
	}
	actionableActiveRun := func(_ context.Context, _ string) (*api.WorkflowRun, error) {
		mu.Lock()
		actionableRunCalls++
		call := actionableRunCalls
		mu.Unlock()
		if call == 1 {
			return nil, errors.New("transient actionability workflow store read failure")
		}
		return runningRun, nil
	}
	actionableActiveRunVars := func(_ context.Context, _ string) (map[string]any, error) {
		mu.Lock()
		actionableVarsCalls++
		call := actionableVarsCalls
		mu.Unlock()
		if call == 1 {
			return nil, errors.New("transient actionability workflow vars read failure")
		}
		return stampedVars, nil
	}
	loop.SetDeps(loopwake.LoopDeps{
		GetSession: func(_ context.Context, id string) (*api.Session, error) {
			return &api.Session{ID: id}, nil
		},
		Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
			return settings.DefaultSessionLimits(), nil
		},
		IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
		ParentWorkerReading: func(_ context.Context, s *api.Session) (workeroutcomes.ParentReading, error) {
			return workeroutcomes.ParentReading{CoordinatorSessionID: s.ID, Known: true}, nil
		},
		WorkflowSource: &loopwake.WorkflowDomains{
			Runs: stubActiveRunSource{
				active: admissionActiveRun,
				vars:   func(context.Context, string) (map[string]any, error) { return stampedVars, nil },
			},
			Approvals:   noOpApproval{},
			Obligations: noOpObligation{},
		},
		HostWakeActionable: loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
			ActiveRun:     actionableActiveRun,
			ActiveRunVars: actionableActiveRunVars,
		}),
		RunPrompt: func(_ context.Context, in loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			mu.Lock()
			deliveries++
			gotPhase, _ = in.Env.Vars["advance_held_phase"].(string)
			mu.Unlock()
			close(turnDone)
			return &promptresult.Result{}, nil
		},
	})

	_ = loop.Nudges.Nudge(t.Context(), "sess-1", anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{
		AdvanceHeld: &anchor.PhaseEntryPrompt{RunID: "run-1", PhaseID: "hunt", EntryID: 3},
		Vars:        map[string]any{"advance_held": true, "advance_held_phase": "hunt"},
	})

	// Each failed read holds the wake until the next pass.
	for range 4 {
		loop.Subscriptions.AskAgain(t.Context())
		loop.Turns.WaitForAsyncTurns(t.Context())
	}
	select {
	case <-turnDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for retried advance_held_phase coordinator turn after lookup failures")
	}
	mu.Lock()
	admCalls, actRunCalls, actVarsCalls, gotDeliveries, phase := admissionRunCalls, actionableRunCalls, actionableVarsCalls, deliveries, gotPhase
	mu.Unlock()
	if admCalls < 2 {
		t.Fatalf("admission ActiveRun calls = %d, want >= 2 (retry after initial admission lookup failure)", admCalls)
	}
	if actRunCalls < 2 {
		t.Fatalf("actionability ActiveRun calls = %d, want >= 2 (retry after initial actionability run failure)", actRunCalls)
	}
	if actVarsCalls < 2 {
		t.Fatalf("actionability ActiveRunVars calls = %d, want >= 2 (retry after initial actionability vars failure)", actVarsCalls)
	}
	if gotDeliveries != 1 {
		t.Fatalf("deliveries = %d, want 1", gotDeliveries)
	}
	if phase != "hunt" {
		t.Fatalf("delivered advance_held_phase = %q, want hunt", phase)
	}

	// Control: when the retried ActiveRunVars lookup shows a newer entry, the stale wake is dropped.
	stalePred := loopwake.BuildHostWakeActionable(loopwake.HostWakeActionableDeps{
		ActiveRun: func(context.Context, string) (*api.WorkflowRun, error) { return runningRun, nil },
		ActiveRunVars: func(_ context.Context, _ string) (map[string]any, error) {
			return runstate.StampPhaseWake(nil, runstate.PhaseWakeRecord{
				EntryID: 4, Kind: runstate.PhaseWakeEntry, Phase: "hunt", WakeOwed: true,
			}), nil
		},
	})
	if reason, err := stalePred(t.Context(), loopwake.HostWakeActionableInput{
		SessionID: "sess-1",
		Wake:      anchor.PhaseAdvanced,
		Env:       anchor.Envelope{AdvanceHeld: &anchor.PhaseEntryPrompt{RunID: "run-1", PhaseID: "hunt", EntryID: 3}},
	}); err != nil || reason != api.WakeReasonNonActionable {
		t.Fatalf("stale entry wake reason = (%q, %v), want %q", reason, err, api.WakeReasonNonActionable)
	}
}
