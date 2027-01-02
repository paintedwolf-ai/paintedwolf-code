package postturn

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

type postTurnCalls struct {
	worker   bool
	mode     api.SessionMode
	emits    int
	lastID   anchor.ID
	audit    error
	takeErr  error
	takes    int
	audited  bool
	takeLast bool
}

type phaseExitFrameSource struct{}

func (phaseExitFrameSource) BuildCoordinatorTurnFrame(context.Context, string, *api.Session) (inject.CoordinatorTurnFrame, error) {
	return inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{
			WorkflowID:         "wf-1",
			CurrentPhase:       "verify",
			RunStatus:          string(api.WorkflowRunStatusRunning),
			AdvanceWhenGateMet: string(api.AdvanceWhenGateMetCoordinator),
		},
		Runtime: inject.WorkflowRuntimeSnapshot{
			PhaseExit: &inject.PhaseExitView{Kind: "proof"},
			Phases: []inject.WorkflowPhaseRow{{
				ID:    "verify",
				Gates: []inject.WorkflowGateState{{ID: "g1", Satisfied: true}},
			}},
		},
	}, nil
}

func (c *postTurnCalls) Get(context.Context, string) (*api.Session, error) {
	sess := &api.Session{ID: "coordinator", Mode: c.mode}
	if c.worker {
		sess.ParentSessionID = "parent"
	}
	return sess, nil
}
func (c *postTurnCalls) GetMessages(context.Context, string) ([]api.Message, error) { return nil, nil }
func (c *postTurnCalls) AfterPrompt(context.Context, string, []string) error {
	c.audited = true
	return c.audit
}
func (c *postTurnCalls) Emit(_ context.Context, _ string, id anchor.ID, _ anchor.Envelope) {
	c.emits++
	c.lastID = id
}
func (c *postTurnCalls) QueueAdvisories(context.Context, string, []guidance.GuidanceNudge) {}
func (c *postTurnCalls) TakeTurnPolicy(context.Context, string, string) ([]api.Message, error) {
	c.takes++
	c.takeLast = c.audited
	return nil, c.takeErr
}

// Whatever way the hooks end, a coordinator's post-turn feedback commits before the
// session can take another user message, so it never lands under that question.
func TestEveryPostTurnExitCommitsFeedbackWithTheEndedTurn(t *testing.T) {
	escalated := guidance.ErrGroundingEscalated
	for name, tc := range map[string]struct {
		calls     *postTurnCalls
		grounded  bool
		phaseExit bool
		parked    bool
		wantErr   error
	}{
		"audit passes":          {calls: &postTurnCalls{}, grounded: true},
		"audit escalates":       {calls: &postTurnCalls{audit: escalated}, grounded: true, wantErr: escalated},
		"audit nudges":          {calls: &postTurnCalls{audit: &guidance.ErrGroundingNudge{}}, grounded: true},
		"audit errors":          {calls: &postTurnCalls{audit: errors.New("audit failed")}, grounded: true},
		"no audit":              {calls: &postTurnCalls{}},
		"commit fails":          {calls: &postTurnCalls{takeErr: errors.New("store unavailable")}, grounded: true},
		"a wait holds the turn": {calls: &postTurnCalls{audit: escalated}, grounded: true, parked: true},
		"workflow phase exit":   {calls: &postTurnCalls{}, grounded: true, phaseExit: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := New(tc.calls, tc.calls, tc.calls)
			if tc.grounded {
				m.SetGrounding(tc.calls)
			}
			if tc.phaseExit {
				m.SetFrame(phaseExitFrameSource{})
			}
			err := m.After(t.Context(), Ended{SessionID: "coordinator", ProfileID: "coordinator", Parked: tc.parked})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.calls.takes != 1 {
				t.Fatalf("feedback commits = %d, want 1", tc.calls.takes)
			}
			if tc.phaseExit {
				if tc.calls.emits != 1 || tc.calls.lastID != anchor.PhaseExitRequired {
					t.Fatalf("workflow phase exit emitted (%d, %q), want (1, %q)", tc.calls.emits, tc.calls.lastID, anchor.PhaseExitRequired)
				}
				if tc.calls.audited {
					t.Fatal("workflow phase exit did not short-circuit grounding audit")
				}
				return
			}
			if tc.parked {
				if tc.calls.audited {
					t.Fatal("a turn that goes on later was checked as ended")
				}
				return
			}
			if tc.grounded && !tc.calls.takeLast {
				t.Fatal("feedback committed before the audit that produces it")
			}
		})
	}
}

// A worker's turn has no next user message, and its feedback stays for its own loop.
func TestWorkerPostTurnLeavesFeedbackStaged(t *testing.T) {
	calls := &postTurnCalls{worker: true}
	testutil.FailErr(t, "after", New(calls, calls, calls).After(t.Context(), Ended{SessionID: "worker", ProfileID: "implementer"}))
	if calls.takes != 0 {
		t.Fatalf("feedback commits = %d, want 0", calls.takes)
	}
}

func TestProgressMissingSkipsAskModeAndUnofferedTools(t *testing.T) {
	askCalls := &postTurnCalls{mode: api.SessionModeAsk}
	askSvc := New(askCalls, askCalls, askCalls)
	askSvc.SetProgress(progresstest.New(t, "coordinator"))
	askSvc.ProgressMissing(t.Context(), "coordinator", []string{"write"})
	if askCalls.emits != 0 {
		t.Fatalf("Ask mode emitted %d progress-missing nudges, want 0", askCalls.emits)
	}

	agentCalls := &postTurnCalls{mode: api.SessionModeAgent}
	agentSvc := New(agentCalls, agentCalls, agentCalls)
	agentSvc.SetProgress(progresstest.New(t, "coordinator"))
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"inspect_source", "update_progress"}))
	agentSvc.ProgressMissing(ctx, "coordinator", []string{"write"})
	if agentCalls.emits != 0 {
		t.Fatalf("unoffered tool emitted %d progress-missing nudges, want 0", agentCalls.emits)
	}

	ctxOffered := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command"}).
		WithProgramTable(toolreach.NewProgramTable(map[string]bool{"sqlite3": true}, nil).
			WithRecordsDatabase(`"$db/records.db"`).
			WithRecordWrites(map[string]bool{"workers.insert": true, "plan.insert": true})))
	agentSvc.ProgressMissing(ctxOffered, "coordinator", []string{"workers.insert"})
	if agentCalls.emits != 1 {
		t.Fatalf("offered gated tool emitted %d progress-missing nudges, want 1", agentCalls.emits)
	}
}

type captureLogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *captureLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}
func (h *captureLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureLogHandler) WithGroup(string) slog.Handler      { return h }

func TestAfterLogsUnhandledGroundingError(t *testing.T) {
	handler := &captureLogHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(prev) })

	calls := &postTurnCalls{audit: errors.New("grounding transcript read failed")}
	svc := New(calls, calls, calls)
	svc.SetGrounding(calls)

	if err := svc.After(t.Context(), Ended{SessionID: "coordinator", ProfileID: "coordinator"}); err != nil {
		t.Fatalf("After returned %v, want nil for non-escalation grounding error", err)
	}

	handler.mu.Lock()
	defer handler.mu.Unlock()
	found := false
	for _, rec := range handler.records {
		if rec.Level < slog.LevelWarn {
			continue
		}
		rec.Attrs(func(a slog.Attr) bool {
			if strings.Contains(a.Value.String(), "grounding transcript read failed") {
				found = true
				return false
			}
			return true
		})
	}
	if !found {
		t.Fatalf("expected warning log recording unhandled AfterPrompt error; got %d log records", len(handler.records))
	}
}
