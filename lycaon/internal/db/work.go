package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"github.com/lycaon/lycaon/internal/descriptors"
	"io"
	"reflect"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/workcount"
	"modernc.org/sqlite"
)

// Work counts what store statements did: rows they changed, including rows
// triggers and cascades changed, rows they returned to the engine, and
// database pages they fetched from the page cache or the file.
type Work struct {
	Statements   int64
	Transactions int64
	RowsChanged  int64
	RowsReturned int64
	PagesFetched int64
	// Peaks bound one step: a statement, or a committed transaction.
	PeakStatementRowsChanged   int64
	PeakTransactionRowsChanged int64
	PeakStatementRowsReturned  int64
}

// Counters names each count for performance records.
func (w Work) Counters() map[string]int64 {
	return map[string]int64{
		"statements":                    w.Statements,
		"transactions":                  w.Transactions,
		"rows_changed":                  w.RowsChanged,
		"rows_returned":                 w.RowsReturned,
		"pages_fetched":                 w.PagesFetched,
		"peak_statement_rows_changed":   w.PeakStatementRowsChanged,
		"peak_transaction_rows_changed": w.PeakTransactionRowsChanged,
		"peak_statement_rows_returned":  w.PeakStatementRowsReturned,
	}
}

// WorkTally accumulates Work from concurrent connections.
type WorkTally struct {
	statements, transactions                               atomic.Int64
	rowsChanged, rowsReturned, pagesFetched                atomic.Int64
	peakStatementChanged, peakTxChanged, peakStatementRows atomic.Int64
}

// Work reads the tally.
func (t *WorkTally) Work() Work {
	return Work{
		Statements: t.statements.Load(), Transactions: t.transactions.Load(),
		RowsChanged: t.rowsChanged.Load(), RowsReturned: t.rowsReturned.Load(), PagesFetched: t.pagesFetched.Load(),
		PeakStatementRowsChanged:   t.peakStatementChanged.Load(),
		PeakTransactionRowsChanged: t.peakTxChanged.Load(),
		PeakStatementRowsReturned:  t.peakStatementRows.Load(),
	}
}

func (t *WorkTally) noteStatement(changed, returned, pages int64) {
	t.statements.Add(1)
	t.rowsChanged.Add(changed)
	t.rowsReturned.Add(returned)
	t.pagesFetched.Add(pages)
	raisePeak(&t.peakStatementChanged, changed)
	raisePeak(&t.peakStatementRows, returned)
}

func (t *WorkTally) noteCommit(changed int64) {
	t.transactions.Add(1)
	raisePeak(&t.peakTxChanged, changed)
}

func raisePeak(peak *atomic.Int64, value int64) {
	for {
		current := peak.Load()
		if value <= current || peak.CompareAndSwap(current, value) {
			return
		}
	}
}

// processWork counts every statement on stores this package opens.
var processWork WorkTally

// ProcessWork is the work of every store statement since the process started.
func ProcessWork() Work { return processWork.Work() }

type workTallyKey struct{}

// WithWorkTally attributes statements run with the returned context to tally,
// in addition to the process count.
func WithWorkTally(ctx context.Context, tally *WorkTally) context.Context {
	return context.WithValue(ctx, workTallyKey{}, tally)
}

func contextTally(ctx context.Context) *WorkTally {
	tally, _ := ctx.Value(workTallyKey{}).(*WorkTally)
	return tally
}

// TableWrite is one table a transaction changed and how.
type TableWrite struct {
	Table string
	Op    string
}

// CommitObserver sees each write transaction's table writes as it commits,
// before the commit is durable. Each connection owns one commit hook, which
// the work count holds, so observation rides on it.
type CommitObserver func([]TableWrite)

var preUpdateOps = map[int32]string{9: "delete", 18: "insert", 23: "update"}

// openCounted opens dsn with every statement counted, and its commits
// reported to observe when set.
func openCounted(dsn string, observe CommitObserver) (*sql.DB, error) {
	return openCountedWithRevisions(dsn, observe, nil)
}

func openCountedWithRevisions(dsn string, observe CommitObserver, revCfg *WatchRevisionConfig) (*sql.DB, error) {
	inner, err := sqlite.NewConnector(dsn)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(workConnector{
		inner:      boundedConnector{inner, descriptors.Primary},
		observe:    observe,
		revTracker: newRevisionTracker(revCfg),
	}), nil
}

type workConnector struct {
	inner      driver.Connector
	observe    CommitObserver
	revTracker *revisionTracker
}

func (c workConnector) Driver() driver.Driver { return c.inner.Driver() }

type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.SessionResetter
	driver.Validator
	sqlite.DBStatus
	RegisterPreUpdateHook(sqlite.PreUpdateHookFn)
	RegisterCommitHook(sqlite.CommitHookFn)
	RegisterRollbackHook(sqlite.RollbackHookFn)
	NewBackup(string) (*sqlite.Backup, error)
}

func (c workConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	inner, ok := raw.(sqliteConn)
	if !ok {
		_ = raw.Close()
		return nil, errors.New("sqlite connection does not expose its work counters")
	}
	conn := &workConn{inner: inner, observe: c.observe, revTracker: c.revTracker}
	inner.RegisterPreUpdateHook(func(d sqlite.SQLitePreUpdateData) {
		if conn.flushing {
			return
		}
		conn.changed++
		if conn.observe != nil || conn.revTracker != nil {
			conn.writes = append(conn.writes, TableWrite{Table: d.TableName, Op: preUpdateOps[d.Op]})
		}
	})
	inner.RegisterCommitHook(func() int32 {
		// Fail-closed invariant: no write to a watched table may ever commit
		// unless commitObservedTx already flushed its revision and wake-work
		// rows in the same transaction. Returning 1 aborts the commit in SQLite.
		if conn.revTracker != nil && !conn.flushing && !conn.revisionsFlushed {
			if len(conn.revTracker.watchedFromWrites(conn.writes)) > 0 {
				conn.unobservedWriteAborted = true
				return 1
			}
		}
		conn.settle(true)
		return 0
	})
	inner.RegisterRollbackHook(func() { conn.settle(false) })
	return conn, nil
}

// workConn is used by one goroutine at a time, and SQLite runs its hooks on
// that goroutine, so its fields need no synchronization.
type workConn struct {
	inner sqliteConn
	// changed counts rows this connection changed; settled is its value when
	// the last transaction ended or the open one began.
	changed, settled int64
	// txTally is the open explicit transaction's tally; stmtTally is the
	// running statement's, which an autocommit transaction settles to.
	txTally, stmtTally *WorkTally
	inTx                   bool
	observe                CommitObserver
	revTracker             *revisionTracker
	flushing               bool
	revisionsFlushed       bool
	unobservedWriteAborted bool
	txCausalIDs            []string
	// writes are the open transaction's table writes, kept only when observed.
	writes []TableWrite
}

func (c *workConn) settle(committed bool) {
	tally := c.stmtTally
	if c.inTx {
		tally = c.txTally
	}
	if committed && c.observe != nil && len(c.writes) > 0 {
		c.observe(c.writes)
	}
	c.writes = c.writes[:0]
	if committed {
		changed := c.changed - c.settled
		processWork.noteCommit(changed)
		workcount.Advance()
		if tally != nil {
			tally.noteCommit(changed)
		}
	}
	c.settled, c.inTx, c.txTally = c.changed, false, nil
}

// pages reads and resets the pages this connection fetched since the last read.
func (c *workConn) pages() int64 {
	hits, _, _ := c.inner.Status(sqlite.DBStatusCacheHit, true)
	misses, _, _ := c.inner.Status(sqlite.DBStatusCacheMiss, true)
	return int64(hits) + int64(misses)
}

func (c *workConn) note(tally *WorkTally, changedBefore, returned int64) {
	changed, pages := c.changed-changedBefore, c.pages()
	processWork.noteStatement(changed, returned, pages)
	workcount.Advance()
	if tally != nil {
		tally.noteStatement(changed, returned, pages)
	}
}

func (c *workConn) exec(ctx context.Context, run func() (driver.Result, error)) (driver.Result, error) {
	workcount.CountStatement(ctx)
	tally, before := contextTally(ctx), c.changed
	c.stmtTally = tally
	result, err := run()
	c.note(tally, before, 0)
	return result, err
}

func (c *workConn) query(ctx context.Context, run func() (driver.Rows, error)) (driver.Rows, error) {
	workcount.CountStatement(ctx)
	tally, before := contextTally(ctx), c.changed
	c.stmtTally = tally
	rows, err := run()
	if err != nil {
		c.note(tally, before, 0)
		return nil, err
	}
	return &workRows{inner: rows, conn: c, tally: tally, changedBefore: before}, nil
}

func (c *workConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.execWithOwner(ctx, query, func() (driver.Result, error) {
		return c.inner.ExecContext(ctx, query, args)
	})
}

func (c *workConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.queryWithOwner(ctx, query, func() (driver.Rows, error) {
		return c.inner.QueryContext(ctx, query, args)
	})
}

func (c *workConn) execWithOwner(ctx context.Context, query string, run func() (driver.Result, error)) (driver.Result, error) {
	if c.inTx {
		if c.revTracker != nil {
			if ids := causalWatchIDsFromContext(ctx); len(ids) > 0 {
				c.txCausalIDs = append(c.txCausalIDs, ids...)
			}
		}
		return c.exec(ctx, run)
	}
	if c.revTracker == nil {
		return c.exec(ctx, run)
	}
	// Explicit connection maintenance path or PRAGMA/VACUUM (forbidden inside
	// a SQLite transaction): runs outside a wrapper tx, with the CommitHook
	// backstop still aborting any watched write.
	if isConnectionMaintenance(ctx) || isNonTransactionalSQL(query) {
		c.unobservedWriteAborted = false
		res, err := c.exec(ctx, run)
		if c.unobservedWriteAborted {
			c.unobservedWriteAborted = false
			return nil, ErrUnobservedWatchedWrite
		}
		return res, err
	}
	// Propagate BeginTx and statement errors directly with ZERO second execution.
	tx, err := c.inner.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		return nil, err
	}
	c.inTx, c.settled, c.txTally = true, c.changed, contextTally(ctx)
	res, err := c.exec(ctx, run)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := c.commitObservedTx(ctx, tx, causalWatchIDsFromContext(ctx)); err != nil {
		return nil, err
	}
	return res, nil
}

func (c *workConn) queryWithOwner(ctx context.Context, query string, run func() (driver.Rows, error)) (driver.Rows, error) {
	if c.inTx {
		if c.revTracker != nil {
			if ids := causalWatchIDsFromContext(ctx); len(ids) > 0 {
				c.txCausalIDs = append(c.txCausalIDs, ids...)
			}
		}
		return c.query(ctx, run)
	}
	if c.revTracker == nil || isConnectionMaintenance(ctx) || isNonTransactionalSQL(query) {
		return c.query(ctx, run)
	}
	tx, err := c.inner.BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		return nil, err
	}
	c.inTx, c.settled, c.txTally = true, c.changed, contextTally(ctx)
	rows, err := c.query(ctx, run)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	wr := rows.(*workRows)
	wr.autoTx = tx
	wr.autoCtx = ctx
	wr.autoCausalIDs = causalWatchIDsFromContext(ctx)
	return wr, nil
}

// isNonTransactionalSQL reports whether query is a SQLite maintenance statement
// (PRAGMA or VACUUM) that SQLite forbids executing inside an explicit transaction.
func isNonTransactionalSQL(query string) bool {
	s := strings.TrimSpace(query)
	if len(s) < 6 {
		return false
	}
	head := strings.ToUpper(s[:6])
	if head == "PRAGMA" || head == "VACUUM" {
		return len(s) == 6 || s[6] == ' ' || s[6] == '\t' || s[6] == '\n' || s[6] == '\r' || s[6] == ';'
	}
	return false
}

func (c *workConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.inner.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &workStmt{inner: stmt, conn: c, query: query}, nil
}

func (c *workConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *workConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.inner.BeginTx(ctx, opts)
	if err == nil {
		c.inTx, c.settled, c.txTally, c.txCausalIDs = true, c.changed, contextTally(ctx), nil
		if ids := causalWatchIDsFromContext(ctx); len(ids) > 0 {
			c.txCausalIDs = append(c.txCausalIDs, ids...)
		}
		if c.revTracker != nil {
			return &workTx{inner: tx, conn: c, ctx: ctx}, nil
		}
	}
	return tx, err
}

type workTx struct {
	inner driver.Tx
	conn  *workConn
	ctx   context.Context
}

func (t *workTx) Commit() error {
	causalIDs := t.conn.txCausalIDs
	t.conn.txCausalIDs = nil
	return t.conn.commitObservedTx(t.ctx, t.inner, causalIDs)
}

func (t *workTx) Rollback() error {
	t.conn.txCausalIDs = nil
	return t.inner.Rollback()
}

func (c *workConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *workConn) Close() error                                 { return c.inner.Close() }
func (c *workConn) Ping(ctx context.Context) error               { return c.inner.Ping(ctx) }
func (c *workConn) ResetSession(ctx context.Context) error       { return c.inner.ResetSession(ctx) }
func (c *workConn) IsValid() bool                                { return c.inner.IsValid() }
func (c *workConn) NewBackup(dst string) (*sqlite.Backup, error) { return c.inner.NewBackup(dst) }

type workStmt struct {
	inner driver.Stmt
	conn  *workConn
	query string
}

func (s *workStmt) Close() error  { return s.inner.Close() }
func (s *workStmt) NumInput() int { return s.inner.NumInput() }

func (s *workStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.conn.execWithOwner(ctx, s.query, func() (driver.Result, error) {
		return s.inner.(driver.StmtExecContext).ExecContext(ctx, args)
	})
}

func (s *workStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.conn.queryWithOwner(ctx, s.query, func() (driver.Rows, error) {
		return s.inner.(driver.StmtQueryContext).QueryContext(ctx, args)
	})
}

func (s *workStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), namedValues(args))
}

func (s *workStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), namedValues(args))
}

func namedValues(args []driver.Value) []driver.NamedValue {
	named := make([]driver.NamedValue, len(args))
	for i, value := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: value}
	}
	return named
}

// workRows counts rows as the engine reads them and settles the statement on
// Close, when every page it fetched has been fetched.
type workRows struct {
	inner         driver.Rows
	conn          *workConn
	tally         *WorkTally
	changedBefore int64
	returned      int64
	closed        bool
	autoTx        driver.Tx
	autoCtx       context.Context
	autoCausalIDs []string
	nextErr       error
}

func (r *workRows) Columns() []string { return r.inner.Columns() }

func (r *workRows) Next(dest []driver.Value) error {
	err := r.inner.Next(dest)
	if err == nil {
		r.returned++
	} else if err != io.EOF {
		r.nextErr = err
	}
	return err
}

func (r *workRows) Close() error {
	err := r.inner.Close()
	if !r.closed {
		r.closed = true
		r.conn.note(r.tally, r.changedBefore, r.returned)
		if r.autoTx != nil {
			tx := r.autoTx
			r.autoTx = nil
			if err != nil || r.nextErr != nil {
				_ = tx.Rollback()
			} else if cErr := r.conn.commitObservedTx(r.autoCtx, tx, r.autoCausalIDs); cErr != nil {
				err = cErr
			}
		}
	}
	return err
}

func (r *workRows) ColumnTypeDatabaseTypeName(index int) string {
	return r.inner.(driver.RowsColumnTypeDatabaseTypeName).ColumnTypeDatabaseTypeName(index)
}

func (r *workRows) ColumnTypeLength(index int) (int64, bool) {
	return r.inner.(driver.RowsColumnTypeLength).ColumnTypeLength(index)
}

func (r *workRows) ColumnTypeNullable(index int) (bool, bool) {
	return r.inner.(driver.RowsColumnTypeNullable).ColumnTypeNullable(index)
}

func (r *workRows) ColumnTypePrecisionScale(index int) (int64, int64, bool) {
	return r.inner.(driver.RowsColumnTypePrecisionScale).ColumnTypePrecisionScale(index)
}

func (r *workRows) ColumnTypeScanType(index int) reflect.Type {
	return r.inner.(driver.RowsColumnTypeScanType).ColumnTypeScanType(index)
}
