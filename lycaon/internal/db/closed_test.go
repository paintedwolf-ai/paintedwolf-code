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
