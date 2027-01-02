package store

import (
	"database/sql"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type owedRewindState struct {
	exists     bool
	open       bool
	startsTurn bool
}

func readOwedRewindState(t *testing.T, database db.DBTX, sessionID string, occ owedresults.Occurrence) owedRewindState {
	t.Helper()
	var closedAt sql.NullString
	var startsTurn int
	err := database.QueryRowContext(t.Context(),
		`SELECT closed_at, starts_turn FROM owed_results WHERE session_id = ? AND kind = ? AND source_id = ? AND attempt = ?`,
		sessionID, string(occ.Kind), occ.SourceID, occ.Attempt).Scan(&closedAt, &startsTurn)
	if err == sql.ErrNoRows {
		return owedRewindState{}
	}
	testutil.FailErr(t, "read owed row", err)
	return owedRewindState{exists: true, open: !closedAt.Valid, startsTurn: startsTurn == 1}
}

func seedOwedRewindFixture(t *testing.T, kind owedresults.Kind, shown bool) (*Repositories, *api.Session, owedresults.Occurrence) {
	t.Helper()
	ctx := t.Context()
	st := openTurnSQLStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	database := st.core.db
	const showing = 2 // The work starts between messages 0 (t=0) and 1 (t=2).
	for i := range 4 {
		testutil.FailErr(t, "append", st.Transcript.AppendMessages(ctx, sess.ID, userMessage(fmt.Sprintf("m%d", i), "text")))
		_, err := database.ExecContext(ctx, `UPDATE session_entries SET created_at = ? WHERE id = ?`,
			fmt.Sprintf("2026-01-01T00:0%d:00.000000000Z", 2*i), fmt.Sprintf("m%d", i))
		testutil.FailErr(t, "time message", err)
	}
	const startedAt = "2026-01-01T00:01:00.000000000Z"
	var occurrence owedresults.Occurrence
	switch kind {
	case owedresults.KindWorkerResult:
		testdbseed.InsertWorkerJob(t, database, "job", "child")
		_, err = database.ExecContext(ctx,
			`UPDATE worker_jobs SET parent_session_id = ?, source_tool_call_id = 'call', status = 'complete', created_at = ? WHERE id = 'job'`,
			sess.ID, startedAt)
		testutil.FailErr(t, "place worker job", err)
		occurrence = owedresults.Occurrence{Kind: kind, SourceID: "job", Attempt: 1}
	case owedresults.KindWorkerQuestion:
		testdbseed.InsertWorkerJob(t, database, "job", "child")
		_, err = database.ExecContext(ctx,
			`UPDATE worker_jobs SET parent_session_id = ?, source_tool_call_id = 'call', status = 'waiting', created_at = ? WHERE id = 'job'`,
			sess.ID, startedAt)
		testutil.FailErr(t, "place question job", err)
		occurrence = owedresults.Occurrence{Kind: kind, SourceID: "job", Attempt: 1}
	case owedresults.KindProcess:
		_, err = database.ExecContext(ctx, `INSERT INTO process_runs (handle, attempt, session_id, incarnation, mode, backgrounded, command, started_at)
			VALUES ('job', 1, ?, 'boot', 'background', 1, 'make', ?)`, sess.ID, startedAt)
		testutil.FailErr(t, "place command", err)
		occurrence = owedresults.Occurrence{Kind: kind, SourceID: "job", Attempt: 1}
	case owedresults.KindScan:
		_, err = database.ExecContext(ctx,
			`INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key) VALUES ('scan', '/repo', '[]', 'complete', ?, 'reuse-scan')`,
			startedAt)
		testutil.FailErr(t, "insert scan", err)
		_, err = database.ExecContext(ctx,
			`INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES (?, 'scan', ?)`,
			sess.ID, startedAt)
		testutil.FailErr(t, "bind scan", err)
		occurrence = owedresults.Occurrence{Kind: kind, SourceID: "scan", Attempt: 0}
	default:
		t.Fatalf("unexpected kind %q", kind)
	}
	tx, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin open", err)
	testutil.FailErr(t, "open owed", owedresults.OpenTx(ctx, tx, sess.ID, occurrence, sess.CreatedAt))
	if shown {
		closed, err := owedresults.CloseTx(ctx, tx, sess.ID, fmt.Sprintf("m%d", showing), []owedresults.Occurrence{occurrence})
		testutil.FailErr(t, "close owed", err)
		if len(closed) != 1 {
			t.Fatalf("closed %v", closed)
		}
	}
	testutil.FailErr(t, "commit open", tx.Commit())
	return st, sess, occurrence
}

// Every sequence of two rewinds leaves the exact same owed_results state as the
// direct rewind to the final anchor, across shown and unshown rows and every
// kind of work.
func TestRewindOwesWhatItCutButStillKnowsOf(t *testing.T) {
	t.Parallel()
	const showing = 2
	rewindTo := func(t *testing.T, st *Repositories, sessionID string, cut int) {
		t.Helper()
		tx, err := st.core.db.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin rewind", err)
		_, _, _, err = truncateMessagesTx(t.Context(), st.core, tx, sessionID, fmt.Sprintf("m%d", cut))
		testutil.FailErr(t, "rewind", err)
		testutil.FailErr(t, "commit rewind", tx.Commit())
	}
	// A store reserves connection capacity until its test ends, so each one
	// belongs to a test of its own.
	stateAfter := func(t *testing.T, kind owedresults.Kind, shown bool, cuts ...int) owedRewindState {
		t.Helper()
		var state owedRewindState
		if !t.Run(fmt.Sprintf("cuts=%v", cuts), func(t *testing.T) {
			st, sess, occ := seedOwedRewindFixture(t, kind, shown)
			for _, cut := range cuts {
				rewindTo(t, st, sess.ID, cut)
			}
			state = readOwedRewindState(t, st.core.db, sess.ID, occ)
		}) {
			t.FailNow()
		}
		return state
	}
	for _, kind := range []owedresults.Kind{owedresults.KindWorkerResult, owedresults.KindWorkerQuestion, owedresults.KindScan, owedresults.KindProcess} {
		for _, shown := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/shown=%t", kind, shown), func(t *testing.T) {
				t.Parallel()
				direct := make([]owedRewindState, 4)
				for cut := range 4 {
					got := stateAfter(t, kind, shown, cut)
					direct[cut] = got
					var want owedRewindState
					switch {
					case cut == 0:
						// Start (t=1) is at or after anchor (t=0): row is deleted.
						want = owedRewindState{exists: false}
					case shown && cut <= showing:
						// Start kept, showing message cut: reopened with starts_turn = 0.
						want = owedRewindState{exists: true, open: true, startsTurn: false}
					case shown && cut > showing:
						// Start and showing message both kept: stays closed.
						want = owedRewindState{exists: true, open: false, startsTurn: true}
					default:
						// Unshown and start kept: stays open with starts_turn = 1.
						want = owedRewindState{exists: true, open: true, startsTurn: true}
					}
					if got != want {
						t.Fatalf("direct cut %d: got %+v, want %+v", cut, got, want)
					}
				}
				for first := range 4 {
					for second := 0; second <= first; second++ {
						cuts := []int{first}
						if second < first {
							cuts = append(cuts, second)
						}
						got := stateAfter(t, kind, shown, cuts...)
						if got != direct[second] {
							t.Fatalf("rewind %d -> %d: got %+v, want direct(%d) = %+v", first, second, got, second, direct[second])
						}
					}
				}
			})
		}
	}
}

// A scan whose start was cut by a rewind must not open a new owed row if it
// finishes after the rewind.
func TestScanCutByRewindDoesNotOpenOwedRowLater(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := openTurnSQLStore(t)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	database := st.core.db
	testutil.FailErr(t, "append m0", st.Transcript.AppendMessages(ctx, sess.ID, userMessage("m0", "text")))
	_, err = database.ExecContext(ctx, `UPDATE session_entries SET created_at = '2026-01-01T00:00:00.000000000Z' WHERE id = 'm0'`)
	testutil.FailErr(t, "time m0", err)
	const startedAt = "2026-01-01T00:01:00.000000000Z"
	_, err = database.ExecContext(ctx,
		`INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key) VALUES ('scan-late', '/repo', '[]', 'running', ?, 'reuse-scan-late')`,
		startedAt)
	testutil.FailErr(t, "insert scan", err)
	_, err = database.ExecContext(ctx,
		`INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES (?, 'scan-late', ?)`,
		sess.ID, startedAt)
	testutil.FailErr(t, "bind scan", err)

	tx, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin rewind", err)
	_, _, _, err = truncateMessagesTx(ctx, st.core, tx, sess.ID, "m0")
	testutil.FailErr(t, "rewind", err)
	testutil.FailErr(t, "commit rewind", tx.Commit())

	tx, err = database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin finish", err)
	testutil.FailErr(t, "open scan after rewind", owedresults.OpenScanTx(ctx, tx, "scan-late", sess.CreatedAt))
	testutil.FailErr(t, "commit finish", tx.Commit())

	rows, err := owedresults.Open(ctx, database, sess.ID)
	testutil.FailErr(t, "read owed", err)
	if len(rows) != 0 {
		t.Fatalf("cut scan opened owed rows after rewind: %+v", rows)
	}
}
