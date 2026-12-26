package db_test

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
)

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
