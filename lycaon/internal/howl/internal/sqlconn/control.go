package sqlconn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
)

const (
	MaxSQL            = hardening.MaxSQL
	MaxValue          = hardening.MaxValue
	MaxTicks          = hardening.MaxTicks // Calls of the driver's progress hook.
	MaxAttached       = hardening.MaxAttached
	StorageDeadline   = hardening.StorageDeadline
	StatementDeadline = hardening.StatementDeadline
)

// Limit is the bound of the host that ended a statement: its time, or its work
// in SQLite instructions. One of the two is set.
type Limit struct {
	Time         time.Duration
	Instructions int64
}

func (l *Limit) Error() string {
	if l.Time > 0 {
		return fmt.Sprintf("SQLite statement reached its limit of %v", l.Time)
	}
	return fmt.Sprintf("SQLite statement reached its limit of %d instructions", l.Instructions)
}

// Control is used only while inside Conn.Raw. It requires the staged driver.
type Control interface {
	SetStatementProgress(func() bool)
	SetStatementColumns(func([]sqlite.ColumnInfo))
	SetRawRowLimit(int)
	Autocommit() bool
	StatementEffects() (int64, int64)
	RestoreStatementEffects(int64, int64)
	Inspect(string) (tail int, readonly bool, explain int, params []string, err error)
	Lex(string) (tokens []string, complete bool, err error)
	NewSession(schema string, record func(table string) bool) (*sqlite.Session, error)
	ApplyChangesetFiltered(changeset []byte, filter func(table string) bool) error
	sqlite.AuthorizerRegisterer
}

func Access(c *sql.Conn, fn func(Control) error) error {
	return c.Raw(func(raw any) error {
		ctrl, ok := raw.(Control)
		if !ok {
			return errors.New("managed SQLite driver unavailable")
		}
		return fn(ctrl)
	})
}

func Limits(c *sql.Conn) error {
	for _, row := range hardening.Limits() {
		if row.ID == lib.SQLITE_LIMIT_LENGTH {
			continue
		}
		if _, err := sqlite.Limit(c, row.ID, row.Value); err != nil {
			return err
		}
		if got, err := sqlite.Limit(c, row.ID, -1); err != nil || got < 0 || got > row.Value {
			return fmt.Errorf("SQLite limit %s (%d) unavailable", row.Name, row.ID)
		}
	}
	return LimitRows(c, MaxValue)
}

// LimitRows enforces both SQLite per-value and driver aggregate row bounds.
func LimitRows(c *sql.Conn, limit int) error {
	if _, err := sqlite.Limit(c, lib.SQLITE_LIMIT_LENGTH, limit); err != nil {
		return err
	}
	if got, err := sqlite.Limit(c, lib.SQLITE_LIMIT_LENGTH, -1); err != nil || got <= 0 || got > limit {
		return errors.New("SQLite value limit unavailable")
	}
	return Access(c, func(raw Control) error { raw.SetRawRowLimit(limit); return nil })
}

// Meter bounds one statement by time and by work. It covers preparation,
// reprepare, every fetch and finalization. The callback must close every result
// set before returning the connection.
//
// A transfer of a table the person asked for is not metered. The size of what it
// copies bounds it, and it ends when its caller leaves.
func Meter(ctx context.Context, c *sql.Conn, fn func(context.Context) error) error {
	return meter(ctx, c, StatementDeadline, MaxTicks, fn)
}

// MeterLimit bounds one statement with an explicit time limit.
func MeterLimit(ctx context.Context, c *sql.Conn, limit time.Duration, fn func(context.Context) error) error {
	return meter(ctx, c, limit, MaxTicks, fn)
}

func meter(ctx context.Context, c *sql.Conn, limit time.Duration, ticks int32, fn func(context.Context) error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var spent atomic.Int32
	spent.Store(1)
	if err := Access(c, func(raw Control) error {
		raw.SetStatementProgress(func() bool { return limited.Err() != nil || spent.Add(1) >= ticks })
		return nil
	}); err != nil {
		return err
	}
	defer func() {
		clearErr := Access(c, func(raw Control) error { raw.SetStatementProgress(nil); return nil })
		// A limit names why the work stopped, and so does a caller that left
		// first. A finished statement keeps its result, and a caller that left
		// after a statement's own error does not overwrite it.
		if err != nil {
			if spent.Load() >= ticks {
				err = errors.Join(&Limit{Instructions: int64(ticks) * sqlite.ProgressInstructions}, err)
			} else if e := ctx.Err(); e != nil && interrupted(err) {
				err = errors.Join(e, err)
			} else if limited.Err() != nil && ctx.Err() == nil {
				err = errors.Join(&Limit{Time: StatementDeadline}, err)
			}
		}
		if clearErr != nil {
			err = errors.Join(err, clearErr)
		}
	}()
	return fn(limited)
}

// interrupted reports the error of a statement that did not end by itself.
func interrupted(err error) bool {
	var code *sqlite.Error
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.As(err, &code) && code.Code()&0xff == lib.SQLITE_INTERRUPT
}

// Change runs a statement that changes the connection itself: its transaction,
// its attached databases or the schema of a new file. Once it has begun it runs
// to its end: the driver answers that the context ended even if the statement
// took effect, and the host must know which.
func Change(ctx context.Context, c interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, statement string, args ...any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := c.ExecContext(context.WithoutCancel(ctx), statement, args...)
	return err
}

// Serialize returns the main database of db as the bytes of its file.
func Serialize(ctx context.Context, db *sql.DB) (content []byte, err error) {
	c, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, c.Close()) }()
	err = c.Raw(func(raw any) (err error) {
		s, ok := raw.(interface{ Serialize() ([]byte, error) })
		if !ok {
			return errors.New("managed SQLite driver unavailable")
		}
		content, err = s.Serialize()
		return err
	})
	return content, err
}

func Lex(c *sql.Conn, sql string) (tokens []string, complete bool, err error) {
	err = Access(c, func(raw Control) error {
		var e error
		tokens, complete, e = raw.Lex(sql)
		return e
	})
	return
}

func Authorize(c *sql.Conn, fn sqlite.AuthorizerFn) error {
	return Access(c, func(raw Control) error { return raw.RegisterAuthorizer(fn) })
}
