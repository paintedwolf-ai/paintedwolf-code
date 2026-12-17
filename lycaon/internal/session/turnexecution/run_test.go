package turnexecution

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func newFinishingTurn(t *testing.T, st *store.Repositories) (*Service, store.TurnExecution) {
	t.Helper()
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	journal := execution.NewJournal(st.Turns)
	turn, err := journal.Begin(t.Context(), sess, promptinput.Input{TurnKind: turnkind.User, Text: "Review the project."})
	testutil.FailErr(t, "begin turn", err)
	return &Service{Turns: journal, Settlement: turnsettlement.New(nil, nil, nil, nil, nil, nil)}, turn
}

func TestFinishTurnRecordsShutdownInterruption(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	svc, turn := newFinishingTurn(t, st)
	history := actionoutcome.NewHistory[actionoutcome.TurnRecord](1)
	ctx, outcome := actionoutcome.BeginTurn(t.Context(), history, turn.Turn.SessionID, turn.Turn.ID)
	ctx, cancel := context.WithCancel(ctx)
	svc.Settlement.BeginShutdown()
	cancel()

	_, runErr := svc.finishTurn(ctx, turn, "", nil, ctx.Err(), outcome)
	if !errors.Is(runErr, context.Canceled) || lifecycle.CancellationSource(runErr) != api.TurnCancellationSourceShutdown {
		t.Fatalf("shutdown returned %v", runErr)
	}
	row, err := db.New(st.DB()).GetTurn(t.Context(), turn.Turn.ID)
	testutil.FailErr(t, "read durable turn", err)
	if row.Status != string(store.TurnStatusInterrupted) || row.Error != runErr.Error() {
		t.Fatalf("shutdown journal = %s, %q", row.Status, row.Error)
	}
	records := history.Snapshot()
	if len(records) != 1 || records[0].Outcome != api.TurnOutcomeKindCanceled || records[0].CanceledBy != api.TurnCancellationSourceShutdown {
		t.Fatalf("shutdown outcomes = %+v", records)
	}
}

func TestFinishTurnPreservesIndependentJournalFailureDuringCancellation(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	svc, turn := newFinishingTurn(t, st)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_turn_head BEFORE UPDATE OF status ON turns
		BEGIN SELECT RAISE(ABORT, 'turn head write refused'); END`)
	testutil.FailErr(t, "install journal failure fixture", err)
	history := actionoutcome.NewHistory[actionoutcome.TurnRecord](1)
	ctx, outcome := actionoutcome.BeginTurn(t.Context(), history, turn.Turn.SessionID, turn.Turn.ID)
	ctx, cancel := context.WithCancelCause(ctx)
	cancel(lifecycle.ErrUserStopped)

	result, err := svc.finishTurn(ctx, turn, "", &promptresult.Result{MessageID: "uncommitted"}, ctx.Err(), outcome)
	if result != nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "turn head write refused") || lifecycle.CancellationSource(err) != "" {
		t.Fatalf("failed journal settlement returned result=%+v err=%v", result, err)
	}
	var attemptStatus, turnStatus string
	testutil.FailErr(t, "read durable turn and attempt", st.DB().QueryRowContext(t.Context(), `
		SELECT t.status, a.status FROM turns t JOIN turn_attempts a ON a.id = t.active_attempt_id
		WHERE t.id = ?`, turn.Turn.ID).Scan(&turnStatus, &attemptStatus))
	if turnStatus != string(store.TurnStatusRunning) || attemptStatus != string(store.TurnStatusRunning) {
		t.Fatalf("failed journal commit changed durable state: turn=%s attempt=%s", turnStatus, attemptStatus)
	}
	records := history.Snapshot()
	if len(records) != 1 || records[0].Outcome != api.TurnOutcomeKindFailed || records[0].CanceledBy != "" {
		t.Fatalf("failed journal settlement outcomes = %+v", records)
	}
}

type recordingGuidance struct {
	emitted []anchor.ID
}

func (g *recordingGuidance) PendingIDs(context.Context, string) []string { return nil }
func (g *recordingGuidance) Emit(_ context.Context, _ string, id anchor.ID, _ anchor.Envelope) {
	g.emitted = append(g.emitted, id)
}

func TestRecordPromptOutcomeNotesCloseoutBlockedAndEmitsGateBlocked(t *testing.T) {
	guidance := &recordingGuidance{}
	settlement := turnsettlement.New(nil, nil, nil, nil, nil, nil)
	svc := &Service{Guidance: guidance, Settlement: settlement}

	blocked := &promptresult.CloseoutBlocked{
		Code:           "WORKFLOW_GATES_OPEN_BEFORE_CLOSEOUT",
		Phase:          "implement",
		OpenGateLeaves: []string{"test"},
		Notice:         "Workflow phase implement is waiting on open gate(s): test (WORKFLOW_GATES_OPEN_BEFORE_CLOSEOUT).",
	}
	res := svc.recordPromptOutcome(t.Context(), "sess-1", &promptloop.PromptRunResult{
		LastAssistantID: "notice-1",
		Reach:           toolreach.Offered([]string{"read"}),
		Outcome:         promptresult.OutcomeCloseoutBlocked,
		CloseoutBlocked: blocked,
	})
	if res == nil || !res.IsCloseoutBlocked() || res.CloseoutBlocked != blocked || res.MessageID != "notice-1" {
		t.Fatalf("unexpected outcome result: %+v", res)
	}
	if len(guidance.emitted) != 1 || guidance.emitted[0] != anchor.GateBlocked {
		t.Fatalf("expected GateBlocked kick, got %v", guidance.emitted)
	}
}
