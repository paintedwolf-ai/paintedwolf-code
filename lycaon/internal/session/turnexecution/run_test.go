package turnexecution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/transcript"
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
	turn, err := journal.Begin(t.Context(), sess, promptinput.Input{
		TurnKind: turnkind.User, Text: "Review the project.",
		SubmissionID: testdbseed.InsertPromptReceipt(t, st.DB(), sess.ID, string(store.TurnOriginUser)),
	})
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

func TestRecordNoAssistantOutcome_CarriesTypedFieldsWithoutStaleCompletion(t *testing.T) {
	t.Run("output_truncated preserves blocked eligibility for settlement", func(t *testing.T) {
		guidance := &recordingGuidance{}
		settlement := turnsettlement.New(nil, nil, nil, nil, nil, nil)
		svc := &Service{Guidance: guidance, Settlement: settlement}

		trunc := &promptresult.OutputTruncatedOutcome{FinishReason: "length", NoAutomaticRetry: true}
		elig := &promptresult.EligibilityDisposition{
			Status:               promptresult.EligibilityStatusBlocked,
			BlockReason:          "open_progress",
			WorkerGeneration:     7,
			ProgressVersion:      3,
			PendingProgressCount: 2,
		}
		res := svc.recordNoAssistantOutcome("sess-trunc", &promptloop.PromptRunResult{
			Outcome:         promptresult.OutcomeOutputTruncated,
			OutputTruncated: trunc,
			Eligibility:     elig,
			Reach:           toolreach.Offered([]string{"read"}),
		})
		if res == nil || res.Outcome != promptresult.OutcomeOutputTruncated || res.OutputTruncated != trunc || res.CloseoutBlocked != nil || res.Eligibility != elig || res.MessageID != "" {
			t.Fatalf("unexpected truncated result: %+v", res)
		}
		if got := settlement.Eligibility("sess-trunc"); got != elig {
			t.Fatalf("settlement eligibility = %+v, want blocked disposition %+v", got, elig)
		}
		if len(guidance.emitted) != 0 {
			t.Fatalf("truncated turn must not emit GateBlocked, got %v", guidance.emitted)
		}
	})

	t.Run("output_truncated forwards non-nil CloseoutBlocked without closeout refusal", func(t *testing.T) {
		guidance := &recordingGuidance{}
		settlement := turnsettlement.New(nil, nil, nil, nil, nil, nil)
		svc := &Service{Guidance: guidance, Settlement: settlement}

		trunc := &promptresult.OutputTruncatedOutcome{FinishReason: "length", NoAutomaticRetry: true}
		blocked := &promptresult.CloseoutBlocked{
			Code:        "PROGRESS_OPEN_BEFORE_CLOSEOUT",
			Phase:       "execute",
			PendingRows: []string{"p2"},
		}
		res := svc.recordNoAssistantOutcome("sess-trunc-blocked", &promptloop.PromptRunResult{
			Outcome:         promptresult.OutcomeOutputTruncated,
			OutputTruncated: trunc,
			CloseoutBlocked: blocked,
		})
		if res == nil || res.Outcome != promptresult.OutcomeOutputTruncated || res.IsCloseoutBlocked() || res.CloseoutBlocked != blocked || res.MessageID != "" {
			t.Fatalf("unexpected forwarded CloseoutBlocked result: %+v", res)
		}
		if len(guidance.emitted) != 0 {
			t.Fatalf("truncated turn must not emit GateBlocked, got %v", guidance.emitted)
		}
	})

	t.Run("spend_limit with nil dispositions produces clean incomplete result", func(t *testing.T) {
		guidance := &recordingGuidance{}
		settlement := turnsettlement.New(nil, nil, nil, nil, nil, nil)
		svc := &Service{Guidance: guidance, Settlement: settlement}

		res := svc.recordNoAssistantOutcome("sess-spend-nil", &promptloop.PromptRunResult{
			Outcome: promptresult.OutcomeSpendLimit,
			Reach:   toolreach.Offered([]string{"read"}),
		})
		if res == nil || res.Outcome != promptresult.OutcomeSpendLimit || res.CloseoutBlocked != nil || res.Eligibility != nil || res.MessageID != "" {
			t.Fatalf("unexpected spend_limit nil-disposition result: %+v", res)
		}
		if got := settlement.Eligibility("sess-spend-nil"); got != nil {
			t.Fatalf("nil-disposition spend_limit must not manufacture settlement eligibility, got %+v", got)
		}
		if len(guidance.emitted) != 0 {
			t.Fatalf("spend_limit must not emit GateBlocked, got %v", guidance.emitted)
		}
	})

	t.Run("spend_limit carries fields but does not note stale eligible or side_reply", func(t *testing.T) {
		for _, status := range []promptresult.EligibilityStatus{
			promptresult.EligibilityStatusEligible,
			promptresult.EligibilityStatusSideReply,
		} {
			settlement := turnsettlement.New(nil, nil, nil, nil, nil, nil)
			svc := &Service{Settlement: settlement}
			elig := &promptresult.EligibilityDisposition{
				Status:           status,
				WorkerGeneration: 9,
				ProgressVersion:  4,
			}
			res := svc.recordNoAssistantOutcome("sess-spend", &promptloop.PromptRunResult{
				Outcome:     promptresult.OutcomeSpendLimit,
				Eligibility: elig,
			})
			if res == nil || res.Outcome != promptresult.OutcomeSpendLimit || res.Eligibility != elig || res.MessageID != "" {
				t.Fatalf("status=%s: unexpected spend_limit result: %+v", status, res)
			}
			if got := settlement.Eligibility("sess-spend"); got != nil {
				t.Fatalf("status=%s: incomplete no-assistant spend_limit turn must not record %s eligibility in settlement, got %+v", status, status, got)
			}
		}
	})
}

// Only a chat's turn is held for a fact that could not be read, and the chat
// says so. A worker's round, a stop and a failed turn end as what they are.
func TestAnUnreadFactHoldsOnlyAChatsTurn(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	unread := &noticeerr.UnreadError{Fact: "workflow", Cause: errors.New("store cannot be read")}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		ctx    context.Context
		worker bool
		err    error
		held   bool
	}{
		"chat":        {ctx: t.Context(), err: fmt.Errorf("run the turn: %w", unread), held: true},
		"worker":      {ctx: t.Context(), worker: true, err: unread},
		"stopped":     {ctx: stopped, err: unread},
		"failed turn": {ctx: t.Context(), err: errors.New("provider failed")},
		"finished":    {ctx: t.Context()},
	} {
		sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create chat", err)
		if tc.worker {
			sess, err = st.Sessions.CreateChild(t.Context(), sess, api.SpawnChildRequest{AgentType: "explore", Prompt: "look"})
			testutil.FailErr(t, "create worker", err)
		}
		svc := &Service{
			Settlement: turnsettlement.New(st.Sessions, lifecycle.New(st.Sessions), nil, nil, nil, nil),
			Transcript: transcript.New(st.Sessions, st.Transcript, st.Turns, st.People, nil),
		}
		held := svc.holdUnread(tc.ctx, sess, tc.err)
		if (held != nil) != tc.held {
			t.Fatalf("%s: held = %+v", name, held)
		}
		messages, err := st.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "read transcript", err)
		var notices []string
		for _, message := range messages {
			if message.Kind == api.MessageKindCloseoutBlocked && message.HostSignalID == turnsettlement.WorkflowUnreadCode {
				notices = append(notices, message.ID)
			}
		}
		if !tc.held && len(notices) != 0 || tc.held && (len(notices) != 1 || held.MessageID != notices[0] || !held.IsCloseoutBlocked()) {
			t.Fatalf("%s: notices %v, result %+v", name, notices, held)
		}
	}
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_held_notice BEFORE INSERT ON messages
		WHEN NEW.kind = 'closeout_blocked' BEGIN SELECT RAISE(ABORT, 'notice refused'); END`)
	testutil.FailErr(t, "reject the hold notice", err)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	svc := &Service{
		Settlement: turnsettlement.New(st.Sessions, lifecycle.New(st.Sessions), nil, nil, nil, nil),
		Transcript: transcript.New(st.Sessions, st.Transcript, st.Turns, st.People, nil),
	}
	held := svc.holdUnread(t.Context(), sess, unread)
	messages, err := st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read held transcript", err)
	if !held.IsCloseoutBlocked() || held.MessageID != "" || len(messages) != 0 {
		t.Fatalf("hold after failed notice = %+v, messages = %+v", held, messages)
	}
}
