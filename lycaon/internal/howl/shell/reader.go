package shell

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// Reader exposes a single serialized workspace connection to host
// integrations. It is read-only with connection-local TEMP effects, or opened
// on a staged lease whose commits stay in the staged copy. One cursor may be active.
type Reader struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	parent context.Context
	s      *session
	ctx    context.Context
	active *Cursor
	// unlisted holds the closed session's corrections.
	unlisted []UnlistedValue
}

// MaxStatements bounds every invocation, including changes to attached peers.
const MaxStatements = 128
const ReaderRowLimit = 128 << 10

var ErrPartial = errors.New("incomplete semantic evidence")

type Parameters struct {
	Positional []any
	Named      map[string]any
}

func OpenReader(ctx context.Context, in Invocation) (*Reader, error) {
	return OpenSession(ctx, in, true)
}

// OpenStaged opens a writable connection on the broker's staged lease for
// the operand. Writes and commits never reach the committed root.
func OpenStaged(ctx context.Context, in Invocation) (*Reader, error) {
	r, err := OpenSession(ctx, in, false)
	if err == nil && !r.s.store.isStaged() {
		return nil, &diagnostic{errors.Join(fail(Admission, errNotStaged.Error()), r.Close())}
	}
	return r, err
}

// OpenSession opens a bounded SQL connection with the given access.
func OpenSession(ctx context.Context, in Invocation, readonly bool) (_ *Reader, err error) {
	if len(in.Args) != 1 {
		return nil, fail(Admission, "single database required")
	}
	defer report(ctx, &err)
	in.Stdout, in.Stderr = io.Discard, io.Discard
	s, err := openWorkspace(ctx, in, in.Args[0], readonly)
	if err != nil {
		return nil, err
	}
	if err = sqlconn.LimitRows(s.store.c, ReaderRowLimit); err != nil {
		return nil, &diagnostic{errors.Join(err, s.close(ctx))}
	}
	s.program = true
	child, cancel := context.WithCancel(ctx)
	return &Reader{ctx: child, cancel: cancel, parent: ctx, s: s}, nil
}

// UnlistedValues returns what Result.UnlistedValues reports, once the reader is
// closed and no statement can add to it.
func (r *Reader) UnlistedValues() []UnlistedValue {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unlisted
}

// Result returns a snapshot of the reader's current statement result.
func (r *Reader) Result() Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil {
		return Result{}
	}
	return r.s.result
}

// Conn returns the reader's pinned SQLite connection.
func (r *Reader) Conn() *sql.Conn { return r.s.store.c }

// available reports whether the connection can take an operation now.
func (r *Reader) available() error {
	if r.s == nil || r.active != nil {
		return fail(Admission, "reader unavailable")
	}
	if err := r.s.store.usable(); err != nil {
		return &diagnostic{err}
	}
	return nil
}

func (r *Reader) Close() error {
	r.cancel()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil {
		return nil
	}
	var err error
	if r.active != nil {
		<-r.active.done
		err = r.active.err
		if Kind(err) == Interrupted && r.parent.Err() == nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, io.ErrClosedPipe) {
			err = nil
		}
		r.active = nil
	}
	r.unlisted = r.s.result.UnlistedValues
	err = errors.Join(err, r.s.store.leases["main"].Validate(r.parent), r.s.close(r.parent))
	r.s = nil
	report(r.parent, &err)
	return err
}

// Rollback implements DB-API rollback, which is a no-op in autocommit.
// Requests are serialized with the same validation and SQL controls.
func (r *Reader) Rollback() (err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.available(); err != nil {
		return err
	}
	defer report(r.ctx, &err)
	if r.s.store.autocommit() {
		return r.s.store.leases["main"].Validate(r.ctx)
	}
	return r.s.statement(r.ctx, "ROLLBACK", []string{"ROLLBACK"})
}

// Commit implements DB-API commit. On a staged connection it commits to the
// staged copy; in autocommit it only revalidates the lease.
func (r *Reader) Commit() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil {
		return fail(Admission, "reader unavailable")
	}
	if r.s.store.autocommit() {
		return r.s.store.leases["main"].Validate(r.ctx)
	}
	if err := r.s.statement(r.ctx, "COMMIT", []string{"COMMIT"}); err != nil {
		return &diagnostic{err}
	}
	return nil
}

// BeginImplicit opens the transaction CPython's legacy isolation starts
// before an INSERT, UPDATE, DELETE or REPLACE outside a transaction. It
// reads the statement's first token with SQLite's own tokenizer.
func (r *Reader) BeginImplicit(text string) error {
	return r.BeginImplicitMode(text, "")
}

func (p Parameters) mismatch(plan *admit.Plan, missing string) error {
	return classify(Syntax, &ParameterError{Parameters: len(plan.Params), Values: len(p.Named) + len(p.Positional), Missing: missing})
}

func (p Parameters) bind(plan *admit.Plan) ([]any, map[string]any, error) {
	if len(p.Named)+len(p.Positional) != len(plan.Params) {
		return nil, nil, p.mismatch(plan, "")
	}
	args := make([]any, len(plan.Params))
	named := map[string]any{}
	for i, name := range plan.Params {
		var v any
		switch {
		case name == "" && len(p.Positional) == len(plan.Params):
			v = p.Positional[i]
			if len(plan.Params) == 1 {
				named["?"] = v
			}
			args[i] = v
		case len(name) > 1 && strings.ContainsAny(name[:1], ":@$") && len(p.Named) == len(plan.Params):
			var ok bool
			v, ok = p.Named[name[1:]]
			if !ok {
				return nil, nil, p.mismatch(plan, name)
			}
			named[name] = v
			args[i] = sql.Named(name[1:], v)
		default:
			return nil, nil, classify(Syntax, &ParameterError{Parameters: len(plan.Params), Values: len(plan.Params), Missing: cmp.Or(name, "?"), OtherForm: true})
		}
		switch x := v.(type) {
		case nil, int64:
		case string:
			if !utf8.ValidString(x) || len(x) > ReaderRowLimit {
				return nil, nil, fail(Unsupported, "invalid text")
			}
		case []byte:
			if len(x) > ReaderRowLimit {
				return nil, nil, reached(hardening.BoundValue, ReaderRowLimit)
			}
		case float64:
			if math.IsNaN(x) || math.IsInf(x, 0) {
				return nil, nil, fail(Unsupported, "nonfinite float")
			}
		default:
			return nil, nil, fail(Unsupported, "invalid value")
		}
	}
	return args, named, nil
}

type cursorRow struct {
	values []any
	last   bool
}

// A request channel makes SQLite advance only at the caller's demand. The
// statement reader holds the normal meter and authorizer until cursor close.
type Cursor struct {
	reader     *Reader
	Columns    []string
	RowCount   int64
	LastRowID  int64
	HasRows    bool
	Exhausted  bool
	isDML      bool
	roots      []string
	broker     Broker
	fetch      sync.Mutex
	mu         sync.Mutex
	incomplete bool
	coverage   []recordsql.CoverageRecord
	ready      chan struct{}
	next       chan struct{}
	row        chan cursorRow
	stop       chan struct{}
	done       chan struct{}
	once       sync.Once
	err        error
}

func (r *Reader) Execute(text string, params Parameters) (*Cursor, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.available(); err != nil {
		return nil, err
	}
	text, toks, err := r.statementText(text)
	if err != nil {
		return nil, err
	}
	return r.execute(text, toks, params)
}

func (r *Reader) statementText(text string) (string, []string, error) {
	if len(text) > sqlconn.MaxSQL {
		return "", nil, reached(hardening.BoundStatement, sqlconn.MaxSQL)
	}
	// SQLite stops at the first terminator. Permit trailing SQLite space
	// from multiline inputs without relaxing the single-statement check.
	// Charge the original size above and keep all other tail bytes intact.
	text = strings.TrimRight(text, " \t\n\f\r")
	toks, _, err := sqlconn.Lex(r.s.store.c, text)
	if err != nil || len(toks) == 0 {
		return "", nil, fail(Syntax, "invalid SQL")
	}
	switch schema.Fold(toks[0]) {
	case ".", ";":
		return "", nil, fail(Unsupported, "unsupported reader operation")
	}
	return text, toks, nil
}

func (r *Reader) execute(text string, toks []string, params Parameters) (*Cursor, error) {
	cur := &Cursor{
		reader: r, broker: r.s.store.in.Broker, RowCount: -1, isDML: isDMLToken(toks[0]),
		roots: []string{r.s.store.leases["main"].RootID},
		ready: make(chan struct{}), next: make(chan struct{}), row: make(chan cursorRow), stop: make(chan struct{}), done: make(chan struct{}),
	}
	r.active = cur
	go func() {
		defer close(cur.done)
		s := r.s
		s.reader = cur
		s.params = params
		defer func() { s.reader = nil; s.params = Parameters{}; s.bindings = nil; s.arguments = nil }()
		if err := s.statement(r.ctx, text, toks); err != nil {
			err = nameLimit(err, ReaderRowLimit)
			report(r.ctx, &err)
			cur.err = &diagnostic{err}
			return
		}
		cur.LastRowID = s.connected.rowID
		if cur.isDML {
			cur.RowCount = s.connected.changes
		}
	}()
	select {
	case <-cur.ready:
		if err := cur.Guard(func() error { return nil }); err != nil {
			cur.once.Do(func() { close(cur.stop) })
			<-cur.done
			r.active = nil
			return nil, err
		}
		return cur, nil
	case <-cur.done:
		r.active = nil
		if cur.err != nil {
			return nil, cur.err
		}
		return cur, nil
	}
}

func (c *Cursor) scanNext(ctx context.Context, rows *sql.Rows, deps proof, ncols int) ([]any, bool, error) {
	s := c.reader.s
	more := rows.Next()
	c.captureCoverage(s.records.StatementCoverage())
	if !more {
		return nil, false, rows.Err()
	}
	if s.output.rowsLeft() <= 0 {
		return nil, false, reached(hardening.BoundRows, maxRows)
	}
	values := make([]any, ncols)
	args := make([]any, ncols)
	for i := range args {
		args[i] = &values[i]
	}
	if err := rows.Scan(args...); err != nil {
		return nil, false, err
	}
	if s.records.Untrusted() {
		s.copyState.MarkUntrusted()
	}
	if err := s.store.authorize(ctx, deps); err != nil {
		return nil, false, err
	}
	s.output.delivered.rows++
	return values, true, nil
}

func (c *Cursor) consume(ctx context.Context, rows *sql.Rows, deps proof) error {
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	if len(cols) == 0 {
		return rows.Err()
	}
	c.Columns = cols
	if err := deps.addCoverage(c.reader.s.records.StatementCoverageReads()); err != nil {
		return err
	}
	c.roots = deps.roots(c.reader.s.store.leases["main"].RootID)
	// Capture any coverage recorded by the first step (including prefetch)
	// without advancing delivered counts or running delivery authorization.
	c.captureCoverage(c.reader.s.records.StatementCoverage())
	defer func() { c.captureCoverage(c.reader.s.records.StatementCoverage()) }()
	if !c.isDML {
		c.HasRows = true
		c.LastRowID = c.reader.s.connected.rowID
		close(c.ready)
		delivered := false
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-c.stop:
				c.reader.s.store.tracing = nil
				return nil
			case <-c.next:
			}
			values, ok, err := c.scanNext(ctx, rows, deps, len(cols))
			if err != nil {
				return err
			}
			if !ok {
				c.reader.s.empty = !delivered
				return c.Guard(func() error { return nil })
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-c.stop:
				c.reader.s.store.tracing = nil
				return nil
			case c.row <- cursorRow{values: values}:
				delivered = true
			}
		}
	}
	// For DML with RETURNING, step the first row during Execute and maintain a
	// one-row lookahead so writes execute even if unread and fetching the exact
	// final row finishes the statement without an extra empty Next call.
	pending, ok, err := c.scanNext(ctx, rows, deps, len(cols))
	if err != nil {
		return err
	}
	if !ok {
		c.reader.s.empty = true
		return c.Guard(func() error { return nil })
	}
	c.HasRows = true
	// RETURNING exposes the insert ID before the final row count is known.
	if err := sqlconn.Access(c.reader.Conn(), func(raw sqlconn.Control) error {
		_, c.LastRowID = raw.StatementEffects()
		return nil
	}); err != nil {
		return err
	}
	c.RowCount = 0
	close(c.ready)
	var pendingErr error
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.stop:
			c.reader.s.store.tracing = nil
			return nil
		case <-c.next:
		}
		if pendingErr != nil {
			return pendingErr
		}
		if err := c.reader.s.store.authorize(ctx, deps); err != nil {
			return err
		}
		values := pending
		nextRow, hasMore, scanErr := c.scanNext(ctx, rows, deps, len(cols))
		if scanErr != nil {
			pendingErr = scanErr
			pending = nil
			hasMore = true
		} else {
			pending = nextRow
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.stop:
			c.reader.s.store.tracing = nil
			return nil
		case c.row <- cursorRow{values: values, last: !hasMore}:
		}
		if !hasMore {
			return c.Guard(func() error { return nil })
		}
	}
}
func (c *Cursor) Next() ([]any, error) {
	c.fetch.Lock()
	defer c.fetch.Unlock()
	select {
	case <-c.done:
		return nil, c.Close()
	case c.next <- struct{}{}:
	}
	select {
	case v := <-c.row:
		if v.last {
			<-c.done
			c.Exhausted = true
			if err := c.Close(); err != nil {
				return nil, err
			}
		}
		return v.values, nil
	case <-c.done:
		return nil, c.Close()
	}
}

// Guard rechecks the complete statement authority at each host-to-guest
// copy, including buffered pages, column headers and the empty terminal page.
func (c *Cursor) Guard(copyPage func() error) error {
	if err := c.reader.ctx.Err(); err != nil {
		return err
	}
	select {
	case <-c.done:
		if c.err != nil {
			return c.err
		}
	default:
	}
	return stopped(c.reader.ctx, c.broker.Guard(c.reader.ctx, c.roots, copyPage))
}
func (c *Cursor) captureCoverage(records []recordsql.CoverageRecord) {
	if len(records) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.incomplete = true
	c.coverage = append([]recordsql.CoverageRecord(nil), records...)
}

// Incomplete reports whether any record relation read by this cursor reported
// incomplete evidence, bound from the first step.
func (c *Cursor) Incomplete() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.incomplete
}

// Status returns 3 when this cursor read incomplete record evidence, else 0.
func (c *Cursor) Status() int {
	if c.Incomplete() {
		return 3
	}
	return 0
}

// Coverage returns the typed coverage rows bound to this cursor's statement.
func (c *Cursor) Coverage() []recordrelations.CoverageEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.coverage) == 0 {
		return nil
	}
	out := make([]recordrelations.CoverageEntry, len(c.coverage))
	for i, rec := range c.coverage {
		out[i] = rec.Entry
	}
	return out
}

func (c *Cursor) Close() error {
	c.once.Do(func() { close(c.stop) })
	<-c.done
	c.reader.mu.Lock()
	if c.reader.active == c {
		c.reader.active = nil
	}
	c.reader.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	return c.Guard(func() error { return nil })
}
