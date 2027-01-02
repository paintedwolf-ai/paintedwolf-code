package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// answeredFixture is a running turn whose reply is stored and not yet published.
type answeredFixture struct {
	*Repositories
	session      string
	submissionID string
	turn         TurnExecution
	output       ModelOutput
	draft        api.Message
}

func newAnsweredFixture(t *testing.T) answeredFixture {
	t.Helper()
	st := openTurnSQLStore(t)
	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	f := answeredFixture{Repositories: st, session: sess.ID, submissionID: uuid.NewString()}
	f.submit(t, f.submissionID)
	_, claimed, err := st.Submissions.ClaimPromptSubmission(ctx, f.submissionID)
	testutil.FailErr(t, "claim prompt", err)
	if !claimed {
		t.Fatal("prompt not claimed")
	}
	f.turn, err = st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{f.submissionID}})
	testutil.FailErr(t, "begin turn", err)
	f.draft = api.Message{ID: uuid.NewString(), Role: api.MessageRoleAssistant, Content: "Complete.", Visibility: api.MessageVisibilityInternal}
	testutil.FailErr(t, "append draft", st.Transcript.AppendMessages(ctx, sess.ID, f.draft))
	f.output, err = st.Turns.SettleModelOutput(ctx, ModelOutput{ID: uuid.NewString(), TurnAttemptID: f.turn.Attempt.ID, SessionID: sess.ID, Iteration: 1, MessageID: f.draft.ID, Content: f.draft.Content})
	testutil.FailErr(t, "settle model output", err)
	return f
}

func (f answeredFixture) submit(t *testing.T, id string) {
	t.Helper()
	sess, err := f.Sessions.Get(t.Context(), f.session)
	testutil.FailErr(t, "read session", err)
	_, _, err = f.Submissions.PutPromptSubmission(t.Context(), PromptSubmission{ID: id, SessionID: sess.ID, ProjectID: sess.ProjectID, InputDigest: id, InputJSON: "{}", Origin: PromptSubmissionOriginUser, SubmittedBy: sess.OwnerPersonID})
	testutil.FailErr(t, "submit prompt", err)
}

func (f answeredFixture) storeAnswer(t *testing.T) {
	t.Helper()
	answer := f.draft
	answer.Visibility = api.MessageVisibilityTranscript
	_, _, err := f.Transcript.StoreAnswer(t.Context(), f.session, answer.ID, withRow(answer), nil)
	testutil.FailErr(t, "store answer", err)
}

func TestAStoredAnswerEndsItsTurnAtTheNextStart(t *testing.T) {
	for name, recoverTurns := range map[string]func(context.Context, answeredFixture) ([]Turn, error){
		"start": func(ctx context.Context, f answeredFixture) ([]Turn, error) { return f.Turns.RecoverTurns(ctx) },
		"session": func(ctx context.Context, f answeredFixture) ([]Turn, error) {
			return f.Turns.RecoverTurnsForSession(ctx, f.session)
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newAnsweredFixture(t)
			f.storeAnswer(t)
			again, err := recoverTurns(ctx, f)
			testutil.FailErr(t, "recover", err)
			if len(again) != 0 {
				t.Fatalf("the answered turn runs again: %+v", again)
			}
			submission, err := f.Submissions.GetPromptSubmission(ctx, f.submissionID)
			testutil.FailErr(t, "read prompt", err)
			var result promptresult.Result
			testutil.FailErr(t, "read prompt result", json.Unmarshal([]byte(submission.ResultJSON), &result))
			if submission.Status != PromptSubmissionComplete || result.MessageID != f.draft.ID {
				t.Fatalf("prompt = %s with result %q, want complete with %s", submission.Status, result.MessageID, f.draft.ID)
			}
			open, err := f.Turns.ListAnsweredTurns(ctx, "")
			testutil.FailErr(t, "list answered turns", err)
			if len(open) != 1 || open[0].AttemptID != f.turn.Attempt.ID || open[0].MessageID != f.draft.ID || open[0].OutputID != f.output.ID {
				t.Fatalf("turns without a closeout = %+v", open)
			}
			answer, err := f.Transcript.GetMessage(ctx, f.session, f.draft.ID)
			testutil.FailErr(t, "read answer", err)
			testutil.FailErr(t, "close turn", f.Turns.CloseAnsweredTurn(ctx, open[0], answer))
			open, err = f.Turns.ListAnsweredTurns(ctx, f.session)
			testutil.FailErr(t, "list answered turns again", err)
			if len(open) != 0 {
				t.Fatalf("the closed turn is listed again: %+v", open)
			}
			var closeout string
			testutil.FailErr(t, "read closeout head", f.core.db.QueryRowContext(ctx, `SELECT COALESCE(closeout_attempt_id,'') FROM session_turn_heads WHERE session_id=?`, f.session).Scan(&closeout))
			if closeout != f.turn.Attempt.ID {
				t.Fatalf("closeout head = %q", closeout)
			}
		})
	}
}

// What keeps a turn going after text was stored: nothing published it as the
// answer, or a person's message joined the turn after it.
func TestATurnWithoutItsLastAnswerRunsAgain(t *testing.T) {
	for name, leave := range map[string]func(*testing.T, answeredFixture){
		"held reply": func(t *testing.T, f answeredFixture) {
			held := f.draft
			held.Content = "Held."
			_, err := replaceMessage(t.Context(), f.Transcript, f.session, held.ID, held)
			testutil.FailErr(t, "store held reply", err)
		},
		"message after the answer": func(t *testing.T, f answeredFixture) {
			f.storeAnswer(t)
			sent := uuid.NewString()
			f.submit(t, sent)
			testutil.FailErr(t, "take the message into the turn", f.Transcript.AppendMessagesWith(t.Context(), f.session, func(tx *sql.Tx) ([]api.Message, error) {
				return []api.Message{{ID: sent, Role: api.MessageRoleUser, Content: "And this."}}, f.Submissions.SettleSentPromptsTx(t.Context(), tx, []string{sent})
			}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAnsweredFixture(t)
			leave(t, f)
			again, err := f.Turns.RecoverTurns(t.Context())
			testutil.FailErr(t, "recover", err)
			if !slices.ContainsFunc(again, func(turn Turn) bool { return turn.ID == f.turn.Turn.ID }) {
				t.Fatalf("turns that run again = %+v, want %s", again, f.turn.Turn.ID)
			}
			open, err := f.Turns.ListAnsweredTurns(t.Context(), "")
			testutil.FailErr(t, "list answered turns", err)
			if len(open) != 0 {
				t.Fatalf("the open turn counts as answered: %+v", open)
			}
		})
	}
}
