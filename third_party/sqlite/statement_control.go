package sqlite

import (
	"errors"
	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
	"strings"
)

// ErrRowLimit is returned before allocating any cells in a managed result row.
var ErrRowLimit = errors.New("SQLite result row limit")

// SetRawRowLimit opts a managed connection into storage-class-accurate raw
// values and bounds the variable-width bytes copied out by each Next call.
func (c *conn) SetRawRowLimit(n int) { c.rowLimit = n }

// SetStatementColumns registers a callback invoked with the executing prepared
// statement's column-origin metadata when a query opens its result rows.
// Pass nil after statement execution.
func (c *conn) SetStatementColumns(fn func([]ColumnInfo)) { c.onColumns = fn }

// ProgressInstructions is how many virtual machine instructions SQLite runs
// between two calls of the statement's progress hook.
const ProgressInstructions = 1000

// SetStatementProgress joins the driver's cancellation hook on a dedicated
// connection. Return true to interrupt. Pass nil after statement finalization.
func (c *conn) SetStatementProgress(stop func() bool) {
	c.progress = stop
	if stop == nil {
		sqlite3.Xsqlite3_progress_handler(c.tls, c.db, 0, 0, 0)
		return
	}
	if !c.canceledRegistered {
		cancellationFlags.Store(c.db, c)
		c.canceledRegistered = true
	}
	c.canceled.Store(0)
	sqlite3.Xsqlite3_progress_handler(c.tls, c.db, ProgressInstructions, cFuncPointer(canceledProgress), c.db)
}

func (c *conn) StatementEffects() (int64, int64) {
	return sqlite3.Xsqlite3_changes64(c.tls, c.db), sqlite3.Xsqlite3_last_insert_rowid(c.tls, c.db)
}
func (c *conn) RestoreStatementEffects(changes, rowid int64) {
	sqlite3.RestoreStatementChanges(c.tls, c.db, changes)
	sqlite3.Xsqlite3_set_last_insert_rowid(c.tls, c.db, rowid)
}
func (c *conn) Autocommit() bool {
	return sqlite3.Xsqlite3_get_autocommit(c.tls, c.db) != 0
}

// Inspect prepares just the first statement, exercising the installed
// authorizer without stepping a statement or executing the tail.
func (c *conn) Inspect(text string) (tail int, readonly bool, explain int, params []string, err error) {
	if strings.IndexByte(text, 0) >= 0 {
		return 0, false, 0, nil, errors.New("NUL in SQL")
	}
	p, err := libc.CString(text)
	if err != nil {
		return
	}
	defer c.free(p)
	next := p
	stmt, err := c.prepareV2(&next)
	if err != nil {
		return
	}
	tail = int(next - p)
	if stmt == 0 {
		readonly = true
		return
	}
	readonly = sqlite3.Xsqlite3_stmt_readonly(c.tls, stmt) != 0
	explain = int(sqlite3.Xsqlite3_stmt_isexplain(c.tls, stmt))
	for i, n := int32(1), sqlite3.Xsqlite3_bind_parameter_count(c.tls, stmt); i <= n; i++ {
		param := sqlite3.Xsqlite3_bind_parameter_name(c.tls, stmt, i)
		name := ""
		if param != 0 {
			name = libc.GoString(param)
		}
		params = append(params, name)
	}
	err = c.finalize(stmt)
	return
}

// ErrorOffset is the byte of the statement at which the last call failed, or -1
// when SQLite knows no place for the error.
func (c *conn) ErrorOffset() int { return int(sqlite3.Xsqlite3_error_offset(c.tls, c.db)) }

func (c *conn) Lex(text string) ([]string, bool, error) {
	if strings.IndexByte(text, 0) >= 0 {
		return nil, false, errors.New("NUL in SQL")
	}
	p, err := libc.CString(text)
	if err != nil {
		return nil, false, err
	}
	defer c.free(p)
	var tokens []string
	for i := 0; i < len(text); {
		n, kind := sqlite3.LexToken(c.tls, p+uintptr(i))
		if n <= 0 || n > len(text)-i {
			return nil, false, errors.New("invalid SQL token")
		}
		if kind != sqlite3.TK_COMMENT && kind != sqlite3.TK_SPACE {
			tokens = append(tokens, text[i:i+n])
		}
		i += n
	}
	return tokens, sqlite3.Xsqlite3_complete(c.tls, p) != 0, nil
}
