package shell

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
	"unicode/utf8"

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
	return openReader(ctx, in, true, false)
}

// OpenStaged opens a writable connection on the broker's staged lease for
// the operand. Writes and commits never reach the committed root.
func OpenStaged(ctx context.Context, in Invocation) (*Reader, error) {
	return openReader(ctx, in, false, true)
}

// OpenSession opens a serialized workspace connection. When readOnly is false,
// persistent writes follow the same admission, transaction, and invocation
// CopyState rules as Run.
func OpenSession(ctx context.Context, in Invocation, readOnly bool) (*Reader, error) {
	return openReader(ctx, in, readOnly, false)
}

func openReader(ctx context.Context, in Invocation, readonly, staged bool) (*Reader, error) {
	if len(in.Args) != 1 {
		return nil, fail(Admission, "single database required")
	}
	in.Stdout, in.Stderr = io.Discard, io.Discard
	if readonly || staged {
		in.AdmitWrite = nil
	}
	s, err := openWorkspace(ctx, in, in.Args[0], readonly)
	if err != nil {
		return nil, &diagnostic{err}
	}
	s.deadlineAfter = in.DeadlineAfter
	if staged && !s.store.isStaged() {
		return nil, &diagnostic{errors.Join(fail(Admission, errNotStaged.Error()), s.close(ctx))}
	}
	if err = sqlconn.LimitRows(s.store.c, ReaderRowLimit); err != nil {
		return nil, &diagnostic{errors.Join(err, s.close(ctx))}
	}
	if !readonly {
		if err := s.store.deliverIntents(ctx); err != nil {
			if !IsDurableOutcome(err) {
				return nil, &diagnostic{errors.Join(err, s.close(ctx))}
			}
		}
	}
	child, cancel := context.WithCancel(ctx)
	return &Reader{ctx: child, cancel: cancel, parent: ctx, s: s}, nil
}

// Conn returns the reader's pinned SQLite connection.
func (r *Reader) Conn() *sql.Conn { return r.s.store.c }

// available reports whether the connection can take an operation now.
func (r *Reader) available() error {
	if r.s == nil || r.active != nil {
		return fail(Admission, "reader unavailable")
	}
	if err := r.s.usable(); err != nil {
		return &diagnostic{err}
	}
	return nil
}

// CopyState returns the invocation copy state attached to this connection.
func (r *Reader) CopyState() *CopyState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil {
		return nil
	}
	return r.s.copyState
}

// Untrusted reports whether any cursor on this connection (or its shared
// CopyState) fetched an untrusted row with an untrusted column in its read set.
func (r *Reader) Untrusted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil {
		return false
	}
	return r.s.result.Untrusted || r.s.copyState.Untrusted()
}

// StageHostRequest validates and stages a host-owned request in this
// connection's active transaction (or settles it immediately in autocommit).
func (r *Reader) StageHostRequest(req HostRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.available(); err != nil {
		return err
	}
	return r.s.stageHostRequest(r.ctx, req)
}

// Prepared holds a statement compiled against a connection before execution.
// Execution still enforces the host invocation's live CopyState.
type Prepared struct {
	owner *Reader
	text  string
	plan  *admit.Plan
}

// Prepare compiles a single SQL statement on this connection without stepping
// it. Copy-state checks run when Execute is called.
func (r *Reader) Prepare(text string) (*Prepared, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.available(); err != nil {
		return nil, err
	}
	if len(text) > sqlconn.MaxSQL {
		return nil, fail(BudgetExceeded, "oversized SQL")
	}
	text = strings.TrimRight(text, " \t\n\f\r")
	toks, _, err := sqlconn.Lex(r.s.store.c, text)
	if err != nil || len(toks) == 0 {
		return nil, fail(Syntax, "invalid SQL")
	}
	switch schema.Fold(toks[0]) {
	case ".", ";", "attach", "detach":
		return nil, fail(Unsupported, "unsupported reader operation")
	}
	p, err := r.s.store.policy.Compile(r.ctx, r.s.store.c, text, toks)
	if err != nil {
		return nil, &diagnostic{prepareError(toks, err)}
	}
	return &Prepared{owner: r, text: text, plan: p}, nil
}

// Execute runs a previously prepared statement under the live invocation
// CopyState, refusing persistent writes if another connection read a
// non-persistable relation since Prepare.
func (p *Prepared) Execute(params Parameters) (*Cursor, error) {
	r := p.owner
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.available(); err != nil {
		return nil, err
	}
	return r.run(p.plan.Tokens[0], params, func(s *session) error {
		s.statements++
		if s.statements > MaxStatements {
			return fail(BudgetExceeded, "statement count exceeded")
		}
		if err := s.store.leases["main"].Validate(r.ctx); err != nil {
			return err
		}
		start := len(s.result.Evidence)
		err := s.askPlan(r.ctx, p.plan)
		if err == nil {
			err = s.meter(r.ctx, func(ctx context.Context) error { return s.executePlan(ctx, p.plan) })
		}
		if err == nil {
			err = s.advancePrefix("sql", p.text, s.result.Evidence[start:])
		}
		if err != nil {
			return &StatementError{Index: max(1, s.statements), Err: err}
		}
		return nil
	})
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
		if errors.Is(err, context.Canceled) && r.parent.Err() == nil {
			err = nil
		}
		r.active = nil
	}
	err = errors.Join(err, r.s.store.leases["main"].Validate(r.parent), r.s.close(r.parent))
	r.s = nil
	if err != nil {
		return &diagnostic{err}
	}
	return nil
}

// Rollback implements DB-API rollback, which is a no-op in autocommit.
// Requests are serialized with the same validation and SQL controls.
func (r *Reader) Rollback() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.available(); err != nil {
		return err
	}
	if r.s.store.autocommit() {
		return r.s.store.leases["main"].Validate(r.ctx)
	}
	if err := r.s.statement(r.ctx, "ROLLBACK", []string{"ROLLBACK"}); err != nil {
		return &diagnostic{err}
	}
	return nil
}

// Commit implements DB-API commit. On a staged connection it commits to the
// staged copy; in autocommit it only revalidates the lease.
func (r *Reader) Commit() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.available(); err != nil {
		return err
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

func (p Parameters) bind(plan *admit.Plan) ([]any, map[string]any, error) {
	if len(p.Named)+len(p.Positional) != len(plan.Params) {
		return nil, nil, fail(Syntax, "parameter count")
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
				return nil, nil, fail(Syntax, "missing parameter")
			}
			named[name] = v
			args[i] = sql.Named(name[1:], v)
		default:
			return nil, nil, fail(Syntax, "unsupported parameter")
		}
		switch x := v.(type) {
		case nil, int64:
		case string:
			if !utf8.ValidString(x) || len(x) > ReaderRowLimit {
				return nil, nil, fail(Unsupported, "invalid text")
			}
		case []byte:
			if len(x) > ReaderRowLimit {
				return nil, nil, fail(BudgetExceeded, "blob limit")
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
// statement owner holds the normal meter and authorizer until cursor close.
type Cursor struct {
	owner      *Reader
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
	if len(text) > sqlconn.MaxSQL {
		return nil, fail(BudgetExceeded, "oversized SQL")
	}
	// SQLite stops at the first terminator. Permit trailing SQLite space
	// from multiline inputs without relaxing the single-statement check.
	// Charge the original size above and keep all other tail bytes intact.
	text = strings.TrimRight(text, " \t\n\f\r")
	toks, _, err := sqlconn.Lex(r.s.store.c, text)
	if err != nil || len(toks) == 0 {
		return nil, fail(Syntax, "invalid SQL")
	}
	switch schema.Fold(toks[0]) {
	case ".", ";":
		return nil, fail(Unsupported, "unsupported reader operation")
	}
	return r.run(toks[0], params, func(s *session) error { return s.statement(r.ctx, text, toks) })
}

// run steps one statement on the reader's connection and returns its cursor.
// The caller holds r.mu.
func (r *Reader) run(verb string, params Parameters, step func(*session) error) (*Cursor, error) {
	dml := isDMLToken(verb)
	cur := &Cursor{
		owner: r, broker: r.s.store.in.Broker, RowCount: -1, isDML: dml,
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
		if err := step(s); err != nil {
			cur.err = &diagnostic{err}
			return
		}
		cur.LastRowID = s.rowID
		if cur.isDML {
			cur.RowCount = s.changes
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
	s := c.owner.s
	more := rows.Next()
	c.captureCoverage(s.records.StatementCoverage())
	if !more {
		return nil, false, rows.Err()
	}
	if s.delivered >= maxRows {
		return nil, false, fail(BudgetExceeded, "row limit")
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
	s.delivered++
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
	if err := deps.addCoverage(c.owner.s.records.StatementCoverageReads()); err != nil {
		return err
	}
	c.roots = deps.roots(c.owner.s.store.leases["main"].RootID)
	// Capture any coverage recorded by the first step (including prefetch)
	// without advancing delivered counts or running delivery authorization.
	c.captureCoverage(c.owner.s.records.StatementCoverage())
	defer func() { c.captureCoverage(c.owner.s.records.StatementCoverage()) }()
	if !c.isDML {
		c.HasRows = true
		c.LastRowID = c.owner.s.rowID
		close(c.ready)
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-c.stop:
				c.owner.s.store.tracing = nil
				return nil
			case <-c.next:
			}
			values, ok, err := c.scanNext(ctx, rows, deps, len(cols))
			if err != nil {
				return err
			}
			if !ok {
				return c.Guard(func() error { return nil })
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-c.stop:
				c.owner.s.store.tracing = nil
				return nil
			case c.row <- cursorRow{values: values}:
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
		return c.Guard(func() error { return nil })
	}
	c.HasRows = true
	c.LastRowID = c.owner.s.rowID
	if c.isDML {
		c.RowCount = 0
	}
	close(c.ready)
	var pendingErr error
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.stop:
			c.owner.s.store.tracing = nil
			return nil
		case <-c.next:
		}
		if pendingErr != nil {
			return pendingErr
		}
		if err := c.owner.s.store.authorize(ctx, deps); err != nil {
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
			c.owner.s.store.tracing = nil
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
	if err := c.owner.ctx.Err(); err != nil {
		return err
	}
	select {
	case <-c.done:
		if c.err != nil {
			return c.err
		}
	default:
	}
	return classify(UnknownObject, c.broker.Guard(c.owner.ctx, c.roots, copyPage))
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
	c.owner.mu.Lock()
	if c.owner.active == c {
		c.owner.active = nil
	}
	c.owner.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	return c.Guard(func() error { return nil })
}
