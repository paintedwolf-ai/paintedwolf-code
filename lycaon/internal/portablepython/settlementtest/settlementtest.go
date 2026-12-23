// Package settlementtest opens the settlement tables for tests.
package settlementtest

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite" // registers the driver
)

// Database opens the session tables a settlement needs in dir. Opening the same
// dir again is what a restarted engine sees. A session exists as soon as one of
// its settlements is saved.
func Database(t testing.TB, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "sessions.db")+"?_txlock=immediate&_pragma=foreign_keys(on)&_pragma=busy_timeout(10000)&_pragma=journal_mode(wal)")
	testutil.FailErr(t, "open settlement database", err)
	t.Cleanup(func() { testutil.FailErr(t, "close settlement database", db.Close()) })
	tx, err := db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin settlement tables", err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS sessions (id TEXT PRIMARY KEY) STRICT`)
	testutil.FailErr(t, "create sessions", err)
	testutil.FailErr(t, "create settlement tables", migrations.PythonReceipts().Apply(t.Context(), tx))
	_, err = tx.ExecContext(t.Context(), `CREATE TRIGGER IF NOT EXISTS settlement_session BEFORE INSERT ON python_settlements
		BEGIN INSERT OR IGNORE INTO sessions (id) VALUES (NEW.session_id); END`)
	testutil.FailErr(t, "create session trigger", err)
	testutil.FailErr(t, "commit settlement tables", tx.Commit())
	return db
}

// Open returns the settlements kept in dir.
func Open(t testing.TB, dir string) *portablepython.SettlementStore {
	t.Helper()
	return portablepython.NewSettlementStore(Database(t, dir))
}

// Contents counts the file changes of executionID that still hold content.
func Contents(t testing.TB, dir, executionID string) int {
	t.Helper()
	var n int
	testutil.FailErr(t, "count contents", Database(t, dir).QueryRowContext(t.Context(),
		`SELECT count(content) FROM python_settlement_steps WHERE execution_id = ?`, executionID).Scan(&n))
	return n
}
