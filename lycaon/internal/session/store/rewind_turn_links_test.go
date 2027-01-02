package store

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type rewindRow struct {
	messageID, turnID string
}

// A rewind removes exactly the turns whose settled model output names a
// transcript row at or after the anchor, whatever the row's kind, role,
// origin, run stamp or payload. Each turn is host-woken, so no submission row
// links it to the transcript.
func TestRewindRemovesTurnsThroughTheirModelOutputs(t *testing.T) {
	t.Parallel()
	for _, kind := range append([]api.MessageKind{""}, api.AllMessageKindValues()...) {
		t.Run(fmt.Sprintf("kind=%q", kind), func(t *testing.T) {
			t.Parallel()
			handle := testdbfixture.Open(t, "rewind.db")
			testdbseed.InsertProjectRoot(t, handle, testdbseed.DefaultProjectID, t.TempDir())
			sessionID, runID := uuid.NewString(), uuid.NewString()
			testdbseed.InsertWorkflowRun(t, handle, runID, sessionID, testdbseed.DefaultProjectID)
			st := NewSQL(handle)
			rows := appendRewindRows(t, st, sessionID, runID, kind)
			if len(rows) == 0 {
				t.Fatal("the store accepted no rows of this kind")
			}
			for anchor := len(rows) - 1; anchor >= 0; anchor-- {
				ord := rewindRowOrd(t, st, sessionID, rows[anchor].messageID)
				if got, want := turnsLeftAfterRewind(t, st, sessionID, ord), rewindTurnIDs(rows[:anchor]); !slices.Equal(got, want) {
					t.Fatalf("rewind from row %d left turns %v, want %v", anchor, got, want)
				}
			}
			if len(rows) > 1 {
				mid := len(rows) / 2
				rewindFrom(t, st, sessionID, rows[mid].messageID)
				if got, want := persistedTurnIDs(t, st, sessionID), rewindTurnIDs(rows[:mid]); !slices.Equal(got, want) {
					t.Fatalf("committed interior rewind from row %d left turns %v, want %v", mid, got, want)
				}
			}
			testutil.FailErr(t, "record outcome", st.Sessions.SetSessionIdle(t.Context(), sessionID, api.SessionIdleDispositionTurnError))
			rewindFrom(t, st, sessionID, rows[0].messageID)
			chat, err := st.Sessions.Get(t.Context(), sessionID)
			testutil.FailErr(t, "read rewound chat", err)
			if chat.IdleDisposition != "" {
				t.Fatalf("rewound chat still states %q for a removed turn", chat.IdleDisposition)
			}
			if got := persistedTurnIDs(t, st, sessionID); len(got) != 0 {
				t.Fatalf("committed rewind from first row left turns %v", got)
			}
		})
	}
}

// appendRewindRows appends one row per role × origin × run stamp × payload,
// each settled as the model output of its own host-woken turn. Progress rows
// without a run stamp are refused by the store and so are not transcript rows.
func appendRewindRows(t *testing.T, st *Repositories, sessionID, runID string, kind api.MessageKind) []rewindRow {
	t.Helper()
	ctx := t.Context()
	var rows []rewindRow
	for _, role := range api.AllMessageRoleValues() {
		for _, origin := range api.AllMessageOriginValues() {
			for _, stamp := range []string{"", runID} {
				for payload := range 3 {
					msg := api.Message{
						ID: uuid.NewString(), Kind: kind, Role: role, Origin: origin, Content: "row",
						Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, WorkflowRunID: stamp,
					}
					switch payload {
					case 1:
						msg.ToolResult = &api.ToolResult{Content: "dispatched", Dispatch: &api.WorkerDispatch{WorkerID: uuid.NewString()}}
					case 2:
						msg.WorkerSummary = &api.WorkerSummaryMeta{WorkerID: uuid.NewString()}
					}
					if err := st.Transcript.AppendMessages(ctx, sessionID, msg); errors.Is(err, ErrWorkflowRunStampRequired) {
						continue
					} else {
						testutil.FailErr(t, "append row", err)
					}
					execution, err := st.Turns.BeginTurn(ctx, TurnStart{
						SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, Origin: TurnOriginLoopWake, InputJSON: `{}`,
						SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.DB(), sessionID, string(TurnOriginLoopWake))},
					})
					testutil.FailErr(t, "begin turn", err)
					outputID := uuid.NewString()
					_, err = st.Turns.SettleModelOutput(ctx, ModelOutput{
						ID: outputID, TurnAttemptID: execution.Attempt.ID, SessionID: sessionID,
						Iteration: 1, MessageID: msg.ID, Content: "row", FinishReason: "stop",
					})
					testutil.FailErr(t, "settle output", err)
					_, err = st.Turns.FinishTurn(ctx, execution.Turn.ID, execution.Attempt.ID, TurnStatusComplete, outputID, "", "")
					testutil.FailErr(t, "finish turn", err)
					rows = append(rows, rewindRow{messageID: msg.ID, turnID: execution.Turn.ID})
				}
			}
		}
	}
	return rows
}

func rewindRowOrd(t *testing.T, st *Repositories, sessionID, messageID string) int64 {
	t.Helper()
	ord, err := st.core.queries.GetSessionMessageOrd(t.Context(), db.GetSessionMessageOrdParams{SessionID: sessionID, ID: messageID})
	testutil.FailErr(t, "read row ord", err)
	return ord
}

// turnsLeftAfterRewind deletes the turns a rewind from ord removes and returns
// the session's remaining turns, without committing.
func turnsLeftAfterRewind(t *testing.T, st *Repositories, sessionID string, ord int64) []string {
	t.Helper()
	tx, err := st.core.db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin rewind probe", err)
	defer func() { _ = tx.Rollback() }()
	testutil.FailErr(t, "delete turns", st.core.queries.WithTx(tx).DeleteTurnsFromSessionOrd(t.Context(), db.DeleteTurnsFromSessionOrdParams{
		TargetSessionID: sessionID, Ord: ord,
	}))
	result, err := tx.QueryContext(t.Context(), `SELECT id FROM turns WHERE session_id = ? ORDER BY id`, sessionID)
	testutil.FailErr(t, "list turns", err)
	defer func() { _ = result.Close() }()
	var ids []string
	for result.Next() {
		var id string
		testutil.FailErr(t, "scan turn", result.Scan(&id))
		ids = append(ids, id)
	}
	testutil.FailErr(t, "finish turns", result.Err())
	return ids
}

func persistedTurnIDs(t *testing.T, st *Repositories, sessionID string) []string {
	t.Helper()
	result, err := st.core.db.QueryContext(t.Context(), `SELECT id FROM turns WHERE session_id = ? ORDER BY id`, sessionID)
	testutil.FailErr(t, "list persisted turns", err)
	defer func() { _ = result.Close() }()
	var ids []string
	for result.Next() {
		var id string
		testutil.FailErr(t, "scan persisted turn", result.Scan(&id))
		ids = append(ids, id)
	}
	testutil.FailErr(t, "finish persisted turns", result.Err())
	return ids
}

func rewindTurnIDs(rows []rewindRow) []string {
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.turnID)
	}
	slices.Sort(ids)
	return ids
}
