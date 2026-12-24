package testdbfixture

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
)

const armedFailure = "armed_statement_failed"

// IsArmedFailure reports whether err carries the failure of an armed statement.
func IsArmedFailure(err error) bool {
	return err != nil && strings.Contains(err.Error(), armedFailure)
}

// FailOnce is a database whose armed statement fails once. Statements inside a
// transaction are not affected.
type FailOnce struct {
	db.Handle
	// TimesOut makes the armed statement run out of time.
	TimesOut bool

	mu    sync.Mutex
	text  string
	nth   int
	fired bool
}

// Arm makes the nth statement from now that contains text fail.
func (f *FailOnce) Arm(text string, nth int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.text, f.nth, f.fired = text, nth, false
}

// During runs operation with its nth statement that contains text failing. A
// statement after operation succeeds, even when operation made fewer than nth.
func (f *FailOnce) During(text string, nth int, operation func()) {
	f.Arm(text, nth)
	defer f.disarm()
	operation()
}

func (f *FailOnce) disarm() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nth = 0
}

// Fired reports whether the armed statement has failed.
func (f *FailOnce) Fired() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fired
}

func (f *FailOnce) DataDir() string { return db.DataDir(f.Handle) }

func (f *FailOnce) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if f.fails(query) {
		return nil, f.failure()
	}
	return f.Handle.ExecContext(ctx, query, args...)
}

func (f *FailOnce) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if f.fails(query) {
		return nil, f.failure()
	}
	return f.Handle.QueryContext(ctx, query, args...)
}

func (f *FailOnce) failure() error {
	if f.TimesOut {
		return context.DeadlineExceeded
	}
	return errors.New(armedFailure)
}

func (f *FailOnce) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if f.fails(query) {
		// Only the driver can give a row its error.
		if f.TimesOut {
			expired, cancel := context.WithDeadline(ctx, time.Unix(0, 0))
			defer cancel()
			return f.Handle.QueryRowContext(expired, query, args...)
		}
		return f.Handle.QueryRowContext(ctx, "SELECT "+armedFailure)
	}
	return f.Handle.QueryRowContext(ctx, query, args...)
}

func (f *FailOnce) fails(query string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.nth == 0 || !strings.Contains(query, f.text) {
		return false
	}
	f.nth--
	f.fired = f.nth == 0
	return f.fired
}
