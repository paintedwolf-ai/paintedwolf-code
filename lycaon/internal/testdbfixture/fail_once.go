package testdbfixture

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
)

var errArmedStatement = errors.New("armed statement failed")

// IsArmedFailure reports whether err carries the failure of an armed statement.
func IsArmedFailure(err error) bool { return errors.Is(err, errArmedStatement) }

// failedRow is a row whose error is err. Only a database can make one.
func failedRow(ctx context.Context, err error) *sql.Row {
	unreachable := sql.OpenDB(refusingConnector{err: err})
	defer func() { _ = unreachable.Close() }()
	return unreachable.QueryRowContext(ctx, "")
}

// refusingConnector is a database that cannot be reached because of err.
type refusingConnector struct{ err error }

func (c refusingConnector) Connect(context.Context) (driver.Conn, error) { return nil, c.err }
func (c refusingConnector) Driver() driver.Driver                        { return c }
func (c refusingConnector) Open(string) (driver.Conn, error)             { return nil, c.err }

// FailOnce is a database whose armed statement fails once. The opening of a
// transaction fails only when any statement may; statements inside one are not
// affected.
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

// ArmAny makes the nth statement from now fail, whatever it is.
func (f *FailOnce) ArmAny(nth int) { f.Arm("", nth) }

// During runs operation with its nth statement that contains text failing. A
// statement after operation succeeds, even when operation made fewer than nth.
func (f *FailOnce) During(text string, nth int, operation func()) {
	f.Arm(text, nth)
	defer f.Disarm()
	operation()
}

// Disarm lets every later statement succeed.
func (f *FailOnce) Disarm() {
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
	return errArmedStatement
}

func (f *FailOnce) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if f.fails(query) {
		return failedRow(ctx, f.failure())
	}
	return f.Handle.QueryRowContext(ctx, query, args...)
}

func (f *FailOnce) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if f.fails("") {
		return nil, f.failure()
	}
	return f.Handle.BeginTx(ctx, opts)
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
