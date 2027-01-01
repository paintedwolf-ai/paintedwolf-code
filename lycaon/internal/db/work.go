package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/workcount"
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

// longHold is how long a write transaction lasts before other writers notice it.
const longHold = 100 * time.Millisecond

// holdTimes sums the long write transactions of the host store by the first
// table each one wrote, which tells what the writers behind it waited for.
type holdTimes struct {
	mu      sync.Mutex
	byTable map[string]time.Duration
}

var processHolds holdTimes

func (h *holdTimes) note(table string, held time.Duration) {
	if table == "" || held < longHold {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.byTable == nil {
		h.byTable = map[string]time.Duration{}
	}
	h.byTable[table] += held
}

func (h *holdTimes) snapshot() map[string]time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return maps.Clone(h.byTable)
}

// LongHolds is the total time of long write transactions since the process
// started, by the first table each one wrote.
func LongHolds() map[string]time.Duration { return processHolds.snapshot() }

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

var (
	appDriverOnce sync.Once
	appDriver     *sqlite.Driver
	appDriverErr  error
)

// TitleFold gives title ordering, filtering and cursors the same comparison key.
// Prefer a lower-case member so ordinary titles keep their existing order.
func TitleFold(title string) string {
	return strings.Map(func(r rune) rune {
		r = unicode.ToLower(r)
		key := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if unicode.IsLower(next) != unicode.IsLower(key) {
				if unicode.IsLower(next) {
					key = next
				}
			} else if next < key {
				key = next
			}
		}
		return key
	}, title)
}

// SQLiteDriver returns the driver that opens every connection of the host store.
func SQLiteDriver() (*sqlite.Driver, error) {
	appDriverOnce.Do(func() {
		drv := &sqlite.Driver{}
		if err := drv.RegisterDeterministicScalarFunction(
			"title_fold",
			1,
			func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
				if len(args) != 1 || args[0] == nil {
					return "", nil
				}
				switch v := args[0].(type) {
				case string:
					return TitleFold(v), nil
				case []byte:
					return TitleFold(string(v)), nil
				default:
					return TitleFold(fmt.Sprint(v)), nil
				}
			},
		); err != nil {
			appDriverErr = fmt.Errorf("register title_fold function: %w", err)
			return
		}
		appDriver = drv
	})
	return appDriver, appDriverErr
}

type appDriverConnector struct {
	drv *sqlite.Driver
	dsn string
}

func (c appDriverConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return c.drv.Open(c.dsn)
}

func (c appDriverConnector) Driver() driver.Driver { return c.drv }

// openCounted opens dsn with every statement counted, and its commits
// reported to observe when set.
func openCounted(dsn string, observe CommitObserver) (*sql.DB, error) {
	return openCountedWithRevisions(dsn, observe, nil)
}

func openCountedWithRevisions(dsn string, observe CommitObserver, revCfg *WatchRevisionConfig) (*sql.DB, error) {
	if _, err := sqlite.NewConnector(dsn); err != nil {
		return nil, err
	}
	drv, err := SQLiteDriver()
	if err != nil {
		return nil, err
	}
	inner := appDriverConnector{drv: drv, dsn: dsn}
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
		if conn.firstWrite == "" {
			conn.firstWrite = d.TableName
		}
		if conn.observe != nil || conn.revTracker != nil {
			conn.writes = append(conn.writes, TableWrite{Table: d.TableName, Op: preUpdateOps[d.Op]})
		}
		if conn.revTracker != nil {
			conn.notePlace(strings.ToLower(d.TableName), preUpdateOps[d.Op], &d)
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
	// the last transaction ended or the open one began; charged counts rows
	// already attributed to completed statements on this connection.
	changed, settled, charged int64
	// txTally is the open explicit transaction's tally; stmtTally is the
	// running statement's, which an autocommit transaction settles to.
	txTally, stmtTally     *WorkTally
	inTx                   bool
	observe                CommitObserver
	revTracker             *revisionTracker
	flushing               bool
	revisionsFlushed       bool
	unobservedWriteAborted bool
	// writes are the open transaction's table writes, kept only when observed.
	writes []TableWrite
	// firstWrite is the first table the open transaction wrote.
	firstWrite string
	// places are where the open transaction's watched rows can be seen.
	places       map[string]*touchedPlaces
	placeColumns placeColumns
	statements   statementCache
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
	clear(c.places)
	if committed {
		changed := c.changed - c.settled
		processWork.noteCommit(changed)
		workcount.Advance()
		if tally != nil {
			tally.noteCommit(changed)
		}
	}
	c.settled = c.changed
}

// pages reads and resets the pages this connection fetched since the last read.
func (c *workConn) pages() int64 {
	hits, _, _ := c.inner.Status(sqlite.DBStatusCacheHit, true)
	misses, _, _ := c.inner.Status(sqlite.DBStatusCacheMiss, true)
	return int64(hits) + int64(misses)
}

func (c *workConn) note(tally *WorkTally, changed, returned int64) {
	c.charged += changed
	pages := c.pages()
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
	c.note(tally, c.changed-before, 0)
	return result, err
}

func (c *workConn) query(ctx context.Context, run func(*workRows) (driver.Rows, error)) (driver.Rows, error) {
	workcount.CountStatement(ctx)
	tally, before, chargedBefore := contextTally(ctx), c.changed, c.charged
	c.stmtTally = tally
	rows := &workRows{conn: c, tally: tally, changedBefore: before, chargedBefore: chargedBefore}
	inner, err := run(rows)
	if err != nil {
		c.statements.release(rows.statement, err)
		c.note(tally, (c.changed-before)-(c.charged-chargedBefore), 0)
		return nil, err
	}
	rows.inner = inner
	return rows, nil
}

// These fixed sqlc queries account for most of the preparation time in
// the command refusal sweeps. The set bounds each connection to one
// program per listed text. Schema work and one-off SQL never enter it.
func reusableStatement(query string) bool {
	switch query {
	case getProjectWithStats, listProjectRoots, getProjectPromotion, getProjectOutsideRootID,
		getProjectRootByID, listProjects, listAllProjectRoots, listProjectPromotions, listProjectOutsideRoots,
		getSession, getSessionUserTurnOrdinal, getSessionWorktree, getSessionModeAuthority,
		insertSession, updateSession, listAttentionCandidateSessions, listPendingCheckpointSessions,
		getUserTurnOpeningMessageID, insertMessage, updateMessage, bumpSessionTranscriptSeq,
		listSessionMessages, listSessionMessagesAfterOrd, listSessionMessagesTail,
		listSessionWorkers, listSessionWorkerJobs, listPendingWorkerOutcomeIDs,
		activeWorkflowRunBySession, getScaffoldVars, getRunManifest, currentApprovalReviewIntent, upsertScanSeries:
		return true
	}
	return false
}

type statementCache struct {
	entries map[string]*cachedStatement
}

type cachedStatement struct {
	driver.Stmt
	query string
	busy  bool
}

func (s *statementCache) acquire(ctx context.Context, conn sqliteConn, query string) (*cachedStatement, error) {
	stmt := s.entries[query]
	if stmt == nil {
		if !reusableStatement(query) {
			return nil, nil
		}
		prepared, err := conn.PrepareContext(ctx, query)
		if err != nil {
			return nil, err
		}
		if s.entries == nil {
			s.entries = make(map[string]*cachedStatement)
		}
		stmt = &cachedStatement{Stmt: prepared, query: query}
		s.entries[query] = stmt
	}
	// A transaction can issue the same query with its first cursor still open.
	if stmt.busy {
		return nil, nil
	}
	stmt.busy = true
	return stmt, nil
}

func (s *statementCache) release(stmt *cachedStatement, err error) {
	if stmt == nil {
		return
	}
	// A failed bind or reset can leave the program unusable.
	if err != nil {
		delete(s.entries, stmt.query)
		_ = stmt.Close()
		return
	}
	stmt.busy = false
}

func (c *workConn) Close() error {
	var err error
	for _, stmt := range c.statements.entries {
		err = errors.Join(err, stmt.Close())
	}
	c.statements.entries = nil
	return errors.Join(err, c.inner.Close())
}

func (c *workConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.execWithOwner(ctx, query, func() (driver.Result, error) {
		stmt, err := c.statements.acquire(ctx, c.inner, query)
		if err != nil {
			return nil, err
		}
		if stmt == nil {
			return c.inner.ExecContext(ctx, query, args)
		}
		result, err := stmt.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
		c.statements.release(stmt, err)
		return result, err
	})
}

func (c *workConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.queryWithOwner(ctx, query, func(rows *workRows) (driver.Rows, error) {
		stmt, err := c.statements.acquire(ctx, c.inner, query)
		if err != nil {
			return nil, err
		}
		if stmt == nil {
			return c.inner.QueryContext(ctx, query, args)
		}
		rows.statement = stmt
		return stmt.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
	})
}

func (c *workConn) execWithOwner(ctx context.Context, query string, run func() (driver.Result, error)) (driver.Result, error) {
	if c.inTx {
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
	tx, err := c.begin(ctx, driver.TxOptions{})
	if err != nil {
		return nil, err
	}
	res, err := c.exec(ctx, run)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return res, nil
}

func (c *workConn) queryWithOwner(ctx context.Context, query string, run func(*workRows) (driver.Rows, error)) (driver.Rows, error) {
	if c.inTx {
		return c.query(ctx, run)
	}
	if c.revTracker == nil || isConnectionMaintenance(ctx) || isNonTransactionalSQL(query) {
		return c.query(ctx, run)
	}
	tx, err := c.begin(ctx, driver.TxOptions{})
	if err != nil {
		return nil, err
	}
	rows, err := c.query(ctx, run)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	wr := rows.(*workRows)
	wr.autoTx = tx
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
	tx, err := c.begin(ctx, opts)
	if err != nil {
		return nil, err
	}
	return tx, nil
}

func (c *workConn) begin(ctx context.Context, opts driver.TxOptions) (*workTx, error) {
	tx, err := c.inner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.inTx, c.settled, c.txTally, c.firstWrite = true, c.changed, contextTally(ctx), ""
	return &workTx{inner: tx, conn: c, ctx: ctx, began: time.Now()}, nil
}

// workTx ends the connection's transaction when Commit or Rollback returns. SQLite
// calls no commit hook for a transaction that wrote nothing.
type workTx struct {
	inner driver.Tx
	conn  *workConn
	ctx   context.Context
	began time.Time
}

func (t *workTx) Commit() error {
	defer t.end()
	return t.conn.commitObservedTx(t.ctx, t.inner)
}

func (t *workTx) Rollback() error {
	defer t.end()
	return t.inner.Rollback()
}

func (t *workTx) end() {
	if !t.conn.inTx {
		return
	}
	processHolds.note(t.conn.firstWrite, time.Since(t.began))
	t.conn.inTx, t.conn.txTally = false, nil
}

func (c *workConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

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
	return s.conn.queryWithOwner(ctx, s.query, func(*workRows) (driver.Rows, error) {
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
	statement     *cachedStatement
	conn          *workConn
	tally         *WorkTally
	changedBefore int64
	chargedBefore int64
	returned      int64
	closed        bool
	autoTx        driver.Tx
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
	if r.closed {
		return nil
	}
	r.closed = true
	err := r.inner.Close()
	r.conn.statements.release(r.statement, err)
	changed := (r.conn.changed - r.changedBefore) - (r.conn.charged - r.chargedBefore)
	r.conn.note(r.tally, changed, r.returned)
	if r.autoTx == nil {
		return err
	}
	tx := r.autoTx
	r.autoTx = nil
	if err != nil || r.nextErr != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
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
