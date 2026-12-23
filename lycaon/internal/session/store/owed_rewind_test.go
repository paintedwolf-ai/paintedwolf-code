package store

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A rewind leaves a result owed exactly when it cut the message that showed it
// and kept the start of the work, and such a row starts no turn.
func TestRewindOwesWhatItCutButStillKnowsOf(t *testing.T) {
	for i := range 8 {
		cut, kind := i%4, []owedresults.Kind{owedresults.KindWorkerResult, owedresults.KindProcess}[i/4]
		t.Run(fmt.Sprintf("%s cut at message %d", kind, cut), func(t *testing.T) {
			ctx := t.Context()
			st := openTurnSQLStore(t)
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			database := st.core.db
			testdbseed.InsertWorkerJob(t, database, "job", "child")
			const showing = 2 // The work starts between messages 0 and 1.
			for i := range 4 {
				testutil.FailErr(t, "append", st.Transcript.AppendMessages(ctx, sess.ID, userMessage(fmt.Sprintf("m%d", i), "text")))
				_, err := database.ExecContext(ctx, `UPDATE session_entries SET created_at = ? WHERE id = ?`, fmt.Sprintf("2026-01-01T00:0%d:00.000000000Z", 2*i), fmt.Sprintf("m%d", i))
				testutil.FailErr(t, "time message", err)
			}
			_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET parent_session_id = ?, source_tool_call_id = 'call', status = 'complete', created_at = '2026-01-01T00:01:00.000000000Z' WHERE id = 'job'`, sess.ID)
			testutil.FailErr(t, "place job", err)
			_, err = database.ExecContext(ctx, `INSERT INTO process_runs (handle, attempt, session_id, incarnation, mode, backgrounded, command, started_at, phase)
				VALUES ('job', 1, ?, 'boot', 'background', 1, 'make', '2026-01-01T00:01:00.000000000Z', 'running')`, sess.ID)
			testutil.FailErr(t, "place command", err)
			occurrence := owedresults.Occurrence{Kind: kind, SourceID: "job", Attempt: 1}
			inTx := func(step string, run func(*sql.Tx) error) {
				t.Helper()
				tx, err := database.BeginTx(ctx, nil)
				testutil.FailErr(t, step, err)
				testutil.FailErr(t, step, run(tx))
				testutil.FailErr(t, step, tx.Commit())
			}
			inTx("open and show", func(tx *sql.Tx) error {
				if err := owedresults.OpenTx(ctx, tx, sess.ID, occurrence, sess.CreatedAt); err != nil {
					return err
				}
				closed, err := owedresults.CloseTx(ctx, tx, sess.ID, owedresults.ClosedByOpening, fmt.Sprintf("m%d", showing), []owedresults.Occurrence{occurrence})
				if err == nil && len(closed) != 1 {
					err = fmt.Errorf("closed %v", closed)
				}
				return err
			})
			inTx("rewind", func(tx *sql.Tx) error {
				_, _, _, err := truncateMessagesTx(ctx, st.core, tx, sess.ID, fmt.Sprintf("m%d", cut))
				return err
			})
			rows, err := owedresults.Open(ctx, database, sess.ID)
			testutil.FailErr(t, "read owed results", err)
			if want := cut >= 1 && cut <= showing; (len(rows) == 1) != want {
				t.Fatalf("owed %v, want owed %t", rows, want)
			}
			if len(rows) == 1 && rows[0].StartsTurn {
				t.Fatal("a rewound result starts a turn")
			}
		})
	}
}
