package db

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestTransactionalWatchRevisionsAndWakeWork(t *testing.T) {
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

	database, err := OpenObservedStoreForTest("file:"+filepath.Join(t.TempDir(), "revisions.db"), nil, revCfg)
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
    advance_kind TEXT NOT NULL DEFAULT 'data' CHECK (advance_kind IN ('data', 'visibility', 'catalog')),
    causal_watch_ids_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(causal_watch_ids_json)),
    created_at TEXT NOT NULL
) STRICT;
CREATE TABLE worker_jobs (id TEXT PRIMARY KEY, status TEXT NOT NULL);
CREATE TABLE unwatched_table (id TEXT PRIMARY KEY);`)
	testutil.FailErr(t, "create tables", err)

	// 1. Rolled-back transaction must NOT advance revision, write wake work, or emit hint.
	tx, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin rollback tx", err)
	_, err = tx.ExecContext(ctx, `INSERT INTO worker_jobs (id, status) VALUES ('j-rollback', 'running')`)
	testutil.FailErr(t, "insert rollback", err)
	testutil.FailErr(t, "rollback", tx.Rollback())

	if len(hints) != 0 {
		t.Fatalf("rollback emitted %d wake hints, want 0", len(hints))
	}

	// 2. Explicit committed transaction with causal ancestry writes revision + wake work atomically.
	causalCtx := WithCausalWatchIDs(ctx, []string{"w-1", "w-2"})
	tx2, err := database.BeginTx(causalCtx, nil)
	testutil.FailErr(t, "begin commit tx", err)
	_, err = tx2.ExecContext(causalCtx, `INSERT INTO worker_jobs (id, status) VALUES ('j-1', 'done')`)
	testutil.FailErr(t, "insert j-1", err)
	testutil.FailErr(t, "commit", tx2.Commit())

	if len(hints) != 1 || len(hints[0]) != 1 || hints[0][0].Table != "worker_jobs" || hints[0][0].Revision != 1 {
		t.Fatalf("unexpected hints after tx commit: %+v", hints)
	}

	// 3. Autocommit DML write also bumps revision atomically in the same transaction.
	_, err = database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'archived' WHERE id = 'j-1'`)
	testutil.FailErr(t, "autocommit update", err)
	if len(hints) != 2 || hints[1][0].Revision != 2 {
		t.Fatalf("unexpected hints after autocommit update: %+v", hints)
	}

	// 4. Unwatched table produces no revision or wake work.
	_, err = database.ExecContext(ctx, `INSERT INTO unwatched_table (id) VALUES ('u-1')`)
	testutil.FailErr(t, "insert unwatched", err)
	if len(hints) != 2 {
		t.Fatalf("unwatched table emitted hint: %+v", hints)
	}

	// 5. ReadTableRevisions and DrainWakeWork see the exact committed state.
	rtx, err := database.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin read tx", err)
	revs, err := ReadTableRevisions(ctx, rtx, []string{"worker_jobs", "event_log"})
	testutil.FailErr(t, "read revisions", err)
	if revs["worker_jobs"] != 2 || revs["event_log"] != 0 {
		t.Fatalf("revisions = %+v, want worker_jobs=2, event_log=0", revs)
	}
	drained, err := DrainWakeWork(ctx, rtx, 10)
	testutil.FailErr(t, "drain wake work", err)
	testutil.FailErr(t, "commit drain", rtx.Commit())

	if len(drained) != 2 {
		t.Fatalf("drained %d rows, want 2", len(drained))
	}
	if len(drained[0].CausalWatchIDs) != 2 || drained[0].CausalWatchIDs[0] != "w-1" || drained[0].CausalWatchIDs[1] != "w-2" {
		t.Fatalf("causal IDs = %+v, want [w-1 w-2]", drained[0].CausalWatchIDs)
	}
}
