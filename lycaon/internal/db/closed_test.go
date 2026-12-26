package db_test

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
)

// Every operation on a closed handle is recognised by identity, through wrapping.
func TestIsDatabaseClosedMatchesClosedHandleErrors(t *testing.T) {
	handle, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "closed.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := handle.Ping(); err != nil {
		t.Fatalf("ping open handle: %v", err)
	}
	expectClosed := func(name string, err error) {
		t.Helper()
		if !db.IsDatabaseClosed(fmt.Errorf("wrapped: %w", err)) {
			t.Fatalf("%s on a closed handle: %v not recognised", name, err)
		}
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	_, execErr := handle.Exec(`SELECT 1`)
	expectClosed("exec", execErr)
	expectClosed("ping", handle.Ping())
	_, txErr := handle.Begin()
	expectClosed("begin", txErr)
	if db.IsDatabaseClosed(errors.New(execErr.Error())) || db.IsDatabaseClosed(sql.ErrConnDone) {
		t.Fatal("an error with the same text but another identity was recognised")
	}
}

func TestIsTransientLockClassifiesSQLiteContentionByErrorType(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	dsn := "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(0)&_pragma=journal_mode(DELETE)"
	holder, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open holder: %v", err)
	}
	defer func() { _ = holder.Close() }()
	if _, err := holder.Exec(`CREATE TABLE items(id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	reader, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	defer func() { _ = reader.Close() }()

	if _, err := holder.Exec(`BEGIN EXCLUSIVE`); err != nil {
		t.Fatalf("begin exclusive: %v", err)
	}
	_, busyErr := reader.Exec(`SELECT id FROM items`)
	_, _ = holder.Exec(`ROLLBACK`)
	if busyErr == nil {
		t.Fatal("expected SQLITE_BUSY under exclusive lock")
	}
	if !db.IsTransientLock(busyErr) {
		t.Fatalf("IsTransientLock(%v) = false, want true", busyErr)
	}
	if !db.IsTransientLock(fmt.Errorf("wrapped: %w", busyErr)) {
		t.Fatalf("IsTransientLock(wrapped %v) = false, want true", busyErr)
	}

	_, syntaxErr := reader.Exec(`SELECT FROM`)
	if syntaxErr == nil {
		t.Fatal("expected SQL syntax error")
	}
	for _, nonTransient := range []error{nil, errors.New("SQLITE_BUSY"), db.ErrDatabaseClosed, sql.ErrConnDone, syntaxErr} {
		if db.IsTransientLock(nonTransient) {
			t.Fatalf("IsTransientLock(%v) = true, want false", nonTransient)
		}
	}
}
