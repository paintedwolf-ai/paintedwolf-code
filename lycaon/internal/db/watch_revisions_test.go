package db

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestTransactionalWatchRevisionsAcrossAllWritePaths(t *testing.T) {
	var hints [][]WakeHintEntry
	revCfg := &WatchRevisionConfig{
		StoreName: "main",
		WatchedTables: map[string]bool{
			"worker_jobs": true,
			"event_log":   true,
		},
		OnWakeHint: func(entries []WakeHintEntry) {
			cp := append([]WakeHintEntry(nil), entries...)
			hints = append(hints, cp)
		},
	}

	dbPath := filepath.Join(t.TempDir(), "revisions.db")
	database, err := openCountedWithRevisions("file:"+dbPath+"?_pragma=foreign_keys(on)", nil, revCfg)
	testutil.FailErr(t, "open observed store", err)
	defer func() { _ = database.Close() }()
	database.SetMaxOpenConns(1)

	ctx := t.Context()
	_, err = database.ExecContext(ctx, `
CREATE TABLE watch_table_revisions (
    table_name TEXT PRIMARY KEY CHECK (table_name != ''),
    revision INTEGER NOT NULL DEFAULT 0 CHECK (revision >= 0),
    updated_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;
CREATE TABLE watch_wake_work (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    store TEXT NOT NULL CHECK (store != ''),
    table_name TEXT NOT NULL CHECK (table_name != ''),
    revision INTEGER NOT NULL CHECK (revision >= 1),
    project_id TEXT NOT NULL DEFAULT '',
    folder TEXT NOT NULL DEFAULT '',
    advance_kind TEXT NOT NULL DEFAULT 'data' CHECK (advance_kind IN ('data', 'visibility', 'catalog')),
    causal_watch_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(causal_watch_ids_json)),
    created_at TEXT NOT NULL
) STRICT;
CREATE TABLE parents (id TEXT PRIMARY KEY);
CREATE TABLE worker_jobs (
    id TEXT PRIMARY KEY,
    parent_id TEXT REFERENCES parents(id) DEFERRABLE INITIALLY DEFERRED,
    status TEXT NOT NULL
);
CREATE TABLE unwatched_table (id TEXT PRIMARY KEY);`)
	testutil.FailErr(t, "create tables", err)

	// 1. Rolled-back explicit transaction discards revision, wake work, and hint.
	tx, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin rollback tx", err)
	_, err = tx.ExecContext(ctx, `INSERT INTO worker_jobs (id, status) VALUES ('j-rollback', 'running')`)
	testutil.FailErr(t, "insert rollback", err)
	testutil.FailErr(t, "rollback", tx.Rollback())
	if len(hints) != 0 {
		t.Fatalf("rollback emitted %d wake hints, want 0", len(hints))
	}

	// 2. Deferred foreign-key failure at commit discards revision, wake work, and hint.
	txDef, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin deferred tx", err)
	_, err = txDef.ExecContext(ctx, `INSERT INTO worker_jobs (id, parent_id, status) VALUES ('j-bad-fk', 'missing-parent', 'running')`)
	testutil.FailErr(t, "insert deferred bad fk", err)
	if cErr := txDef.Commit(); cErr == nil {
		t.Fatal("expected deferred foreign key commit to fail")
	}
	if len(hints) != 0 {
		t.Fatalf("deferred commit failure emitted %d hints, want 0", len(hints))
	}

	// 3. Explicit committed tx with causal ancestry.
	causalCtx := WithCausalWatchIDs(ctx, []string{"w-1", "w-2"})
	tx2, err := database.BeginTx(causalCtx, nil)
	testutil.FailErr(t, "begin commit tx", err)
	_, err = tx2.ExecContext(causalCtx, `INSERT INTO worker_jobs (id, status) VALUES ('j-1', 'done')`)
	testutil.FailErr(t, "insert j-1", err)
	testutil.FailErr(t, "commit", tx2.Commit())
	if len(hints) != 1 || hints[0][0].Revision != 1 {
		t.Fatalf("tx commit hints = %+v, want rev 1", hints)
	}

	// 4. CTE (WITH ...) write via ExecContext (no INSERT/UPDATE prefix!).
	_, err = database.ExecContext(ctx, `WITH src(id, st) AS (VALUES ('j-cte', 'running')) INSERT INTO worker_jobs (id, status) SELECT id, st FROM src`)
	testutil.FailErr(t, "WITH insert", err)
	if len(hints) != 2 || hints[1][0].Revision != 2 {
		t.Fatalf("WITH write hints = %+v, want rev 2", hints)
	}

	// 5. Prepared statement write (stmt.ExecContext).
	stmt, err := database.PrepareContext(ctx, `UPDATE worker_jobs SET status = ? WHERE id = ?`)
	testutil.FailErr(t, "prepare update", err)
	_, err = stmt.ExecContext(ctx, "done", "j-cte")
	testutil.FailErr(t, "exec prepared", err)
	testutil.FailErr(t, "close stmt", stmt.Close())
	if len(hints) != 3 || hints[2][0].Revision != 3 {
		t.Fatalf("prepared write hints = %+v, want rev 3", hints)
	}

	// 6. QueryContext ... RETURNING write (and prepared QueryContext RETURNING).
	var returnedID string
	err = database.QueryRowContext(ctx, `INSERT INTO worker_jobs (id, status) VALUES ('j-ret', 'queued') RETURNING id`).Scan(&returnedID)
	testutil.FailErr(t, "query returning", err)
	if returnedID != "j-ret" || len(hints) != 4 || hints[3][0].Revision != 4 {
		t.Fatalf("QueryContext RETURNING: id=%q hints=%+v", returnedID, hints)
	}

	// 7. Prepared WITH ... UPDATE ... RETURNING.
	pStmt, err := database.PrepareContext(ctx, `WITH target(id) AS (VALUES (?)) UPDATE worker_jobs SET status = 'done' WHERE id IN (SELECT id FROM target) RETURNING id`)
	testutil.FailErr(t, "prepare with returning", err)
	var ret2 string
	err = pStmt.QueryRowContext(ctx, "j-ret").Scan(&ret2)
	testutil.FailErr(t, "query prepared with returning", err)
	testutil.FailErr(t, "close pStmt", pStmt.Close())
	if ret2 != "j-ret" || len(hints) != 5 || hints[4][0].Revision != 5 {
		t.Fatalf("prepared WITH RETURNING: id=%q hints=%+v", ret2, hints)
	}

	// 8. Mixed batch starting with PRAGMA + watched write under maintenance context MUST be aborted by CommitHook.
	if _, err := database.ExecContext(withConnectionMaintenance(ctx), `PRAGMA journal_mode=WAL; INSERT INTO worker_jobs (id, status) VALUES ('j-mixed-bypass', 'done')`); err == nil {
		t.Fatal("expected mixed PRAGMA + watched write batch to be aborted by CommitHook")
	}
	var bypassCount int
	testutil.FailErr(t, "check no mixed bypass row", database.QueryRowContext(ctx, `SELECT count(*) FROM worker_jobs WHERE id = 'j-mixed-bypass'`).Scan(&bypassCount))
	if bypassCount != 0 {
		t.Fatalf("mixed batch committed watched row without revision: count=%d", bypassCount)
	}

	// 9. Raw Exec("BEGIN ... COMMIT") fails immediately without bypassing BeginTx.
	if _, err := database.ExecContext(ctx, `BEGIN IMMEDIATE; INSERT INTO worker_jobs (id, status) VALUES ('j-raw-begin', 'done'); COMMIT`); err == nil {
		t.Fatal("expected raw BEGIN..COMMIT watched write to fail")
	}
	testutil.FailErr(t, "check no raw begin row", database.QueryRowContext(ctx, `SELECT count(*) FROM worker_jobs WHERE id = 'j-raw-begin'`).Scan(&bypassCount))
	if bypassCount != 0 {
		t.Fatalf("raw BEGIN..COMMIT committed watched row without revision: count=%d", bypassCount)
	}

	// 10. Failing control (Decision 278): an independent trigger raising the exact
	// wording "cannot start a transaction within a transaction" must execute ONCE
	// with ZERO retry and ZERO effect!
	_, err = database.ExecContext(ctx, `
CREATE TRIGGER reject_with_tx_wording BEFORE INSERT ON worker_jobs
WHEN NEW.id = 'j-wording-control'
BEGIN
    SELECT RAISE(ABORT, 'cannot start a transaction within a transaction');
END;`)
	testutil.FailErr(t, "create wording control trigger", err)
	var controlTally WorkTally
	controlCtx := WithWorkTally(ctx, &controlTally)
	if _, err := database.ExecContext(controlCtx, `INSERT INTO worker_jobs (id, status) VALUES ('j-wording-control', 'done')`); err == nil {
		t.Fatal("expected wording-control trigger to abort insert")
	}
	if got := controlTally.Work().Statements; got != 1 {
		t.Fatalf("wording-control statement executed %d times, want exactly 1 (no prose-driven retry)", got)
	}
	testutil.FailErr(t, "check no wording control row", database.QueryRowContext(ctx, `SELECT count(*) FROM worker_jobs WHERE id = 'j-wording-control'`).Scan(&bypassCount))
	if bypassCount != 0 {
		t.Fatalf("wording-control insert had effect: count=%d", bypassCount)
	}

	// 11. Independent recovery without hints: open a fresh connection and drain durable wake work.
	readerDB, err := openCountedWithRevisions("file:"+dbPath, nil, nil)
	testutil.FailErr(t, "open independent reader", err)
	defer func() { _ = readerDB.Close() }()
	rtx, err := readerDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin drain tx", err)
	revs, err := ReadTableRevisions(ctx, rtx, []string{"worker_jobs", "event_log"})
	testutil.FailErr(t, "read revisions", err)
	if revs["worker_jobs"] != 5 || revs["event_log"] != 0 {
		t.Fatalf("revisions = %+v, want worker_jobs=5, event_log=0", revs)
	}
	drained, err := DrainWakeWork(ctx, rtx, 10)
	testutil.FailErr(t, "drain wake work", err)
	testutil.FailErr(t, "commit drain", rtx.Commit())
	if len(drained) != 5 {
		t.Fatalf("drained %d durable wake rows, want 5", len(drained))
	}
	if len(drained[0].CausalWatchIDs) != 2 || drained[0].CausalWatchIDs[0] != "w-1" {
		t.Fatalf("first wake row causal IDs = %+v, want [w-1 w-2]", drained[0].CausalWatchIDs)
	}
}
