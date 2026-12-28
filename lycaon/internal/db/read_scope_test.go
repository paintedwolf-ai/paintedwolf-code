package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestReadScopeSingleReaderNeverReentersPool proves with a deliberately
// single-reader (MaxOpenConns=1) pool that QueryContext, QueryRowContext,
// PinReadSnapshot, and InReadSnapshot inside one ReadScope share one pinned
// read-only transaction, see one WAL snapshot across concurrent writes, and
// release the connection cleanly on Close.
func TestReadScopeSingleReaderNeverReentersPool(t *testing.T) {
	ctx := t.Context()
	store, err := Open(filepath.Join(t.TempDir(), "single-reader.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = store.Close() }()

	if _, err := store.ExecContext(ctx, `CREATE TABLE scope_probe (id TEXT PRIMARY KEY, val TEXT NOT NULL)`); err != nil {
		t.Fatalf("create probe table: %v", err)
	}
	if _, err := store.ExecContext(ctx, `INSERT INTO scope_probe(id, val) VALUES('k1', 'v1')`); err != nil {
		t.Fatalf("insert initial row: %v", err)
	}

	// Restrict the reader pool to 1 connection so any second connection
	// acquisition while holding the snapshot would deadlock immediately.
	store.reader.SetMaxOpenConns(1)

	scopedCtx, scope := WithReadScope(ctx)
	tx, owned, err := PinReadSnapshot(scopedCtx, store)
	if err != nil {
		t.Fatalf("PinReadSnapshot: %v", err)
	}
	if owned {
		t.Fatal("PinReadSnapshot reported owned=true inside active ReadScope")
	}

	// Pin the WAL snapshot on the single reader connection.
	var first string
	if err := tx.QueryRowContext(scopedCtx, `SELECT val FROM scope_probe WHERE id = 'k1'`).Scan(&first); err != nil {
		t.Fatalf("initial tx read: %v", err)
	}
	if first != "v1" {
		t.Fatalf("first read = %q, want v1", first)
	}

	// Commit a concurrent write while the single reader connection is held.
	if _, err := store.ExecContext(context.Background(), `UPDATE scope_probe SET val = 'v2' WHERE id = 'k1'`); err != nil {
		t.Fatalf("concurrent update: %v", err)
	}

	// All of QueryRowContext, QueryContext, and InReadSnapshot must reuse the
	// pinned transaction without waiting on the 1-conn pool AND see 'v1'.
	var viaRow string
	if err := store.QueryRowContext(scopedCtx, `SELECT val FROM scope_probe WHERE id = 'k1'`).Scan(&viaRow); err != nil {
		t.Fatalf("QueryRowContext under ReadScope: %v", err)
	}
	if viaRow != "v1" {
		t.Fatalf("QueryRowContext saw %q, want pinned v1", viaRow)
	}

	rows, err := store.QueryContext(scopedCtx, `SELECT val FROM scope_probe WHERE id = 'k1'`)
	if err != nil {
		t.Fatalf("QueryContext under ReadScope: %v", err)
	}
	var viaQuery string
	if rows.Next() {
		if err := rows.Scan(&viaQuery); err != nil {
			_ = rows.Close()
			t.Fatalf("scan QueryContext: %v", err)
		}
	}
	_ = rows.Close()
	if viaQuery != "v1" {
		t.Fatalf("QueryContext saw %q, want pinned v1", viaQuery)
	}

	var viaNested string
	if err := InReadSnapshot(scopedCtx, store, func(nested *sql.Tx) error {
		return nested.QueryRowContext(scopedCtx, `SELECT val FROM scope_probe WHERE id = 'k1'`).Scan(&viaNested)
	}); err != nil {
		t.Fatalf("nested InReadSnapshot under ReadScope: %v", err)
	}
	if viaNested != "v1" {
		t.Fatalf("nested InReadSnapshot saw %q, want pinned v1", viaNested)
	}

	scope.Close()

	// After Close, the single reader connection is released and subsequent
	// statements observe the committed 'v2' without exhausting the 1-conn pool.
	for i := range 5 {
		nextCtx, nextScope := WithReadScope(ctx)
		var after string
		if err := store.QueryRowContext(nextCtx, `SELECT val FROM scope_probe WHERE id = 'k1'`).Scan(&after); err != nil {
			nextScope.Close()
			t.Fatalf("statement %d after close: %v", i, err)
		}
		nextScope.Close()
		if after != "v2" {
			t.Fatalf("statement %d after close = %q, want v2", i, after)
		}
	}
}
