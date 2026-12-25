package shell

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/recordsql"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// Reader exposes a single serialized, read-only workspace to host integrations.
// It retains only connection-local TEMP effects. One cursor may be active.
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
	in.Previews = nil
	in.AdmitWrite = nil
	return OpenSession(ctx, in, true)
}

// OpenSession opens a serialized workspace connection. When readOnly is false,
// persistent writes follow the same admission, transaction, and invocation
// CopyState rules as Run.
func OpenSession(ctx context.Context, in Invocation, readOnly bool) (*Reader, error) {
	if len(in.Args) != 1 {
		return nil, fail(Admission, "single database required")
	}
	in.Stdout, in.Stderr = io.Discard, io.Discard
	s, err := openWorkspace(ctx, in, in.Args[0], readOnly)
	if err != nil {
		return nil, &diagnostic{err}
	}
	s.deadlineAfter = in.DeadlineAfter
	if err = sqlconn.LimitRows(s.store.c, ReaderRowLimit); err != nil {
		return nil, &diagnostic{errors.Join(err, s.close(ctx))}
	}
	if !readOnly {
		if err = s.store.deliverIntents(ctx); err != nil {
			return nil, &diagnostic{errors.Join(err, s.close(ctx))}
		}
	}
	child, cancel := context.WithCancel(ctx)
	return &Reader{ctx: child, cancel: cancel, parent: ctx, s: s}, nil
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

// Bounds reads how far a numbered record relation reaches, under the authority
// that the rows of the schema's database are read with.
func (r *Reader) Bounds(schema string, relation recordrelations.Name) (recordrelations.Bounds, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil {
		return recordrelations.Bounds{}, fail(Admission, "reader unavailable")
	}
	lease := r.s.store.leases[schema]
	if lease == nil {
		return recordrelations.Bounds{}, fail(Admission, "database not attached")
	}
	if err := lease.Validate(r.ctx); err != nil {
		return recordrelations.Bounds{}, err
	}
	bounds, err := r.s.records.Bounds(r.ctx, schema, relation)
	if err != nil {
		return recordrelations.Bounds{}, err
	}
	return bounds, lease.Validate(r.ctx)
}

// StageHostRequest validates and stages a host-owned request in this
// connection's active transaction (or settles it immediately in autocommit).
func (r *Reader) StageHostRequest(req HostRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil {
		return fail(Admission, "reader unavailable")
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
	if r.s == nil || r.active != nil {
		return nil, fail(Admission, "reader unavailable")
	}
	if len(text) > sqlconn.MaxSQL {
		return nil, fail(BudgetExceeded, "oversized SQL")
	}
	text = strings.TrimRight(text, " \t\n\f\r")
	toks, _, err := sqlconn.Lex(r.s.store.c, text)
	if err != nil || len(toks) == 0 {
		return nil, fail(Syntax, "invalid SQL")
	}
	switch admit.Fold(toks[0]) {
	case ".", ";", "attach", "detach":
		return nil, fail(Unsupported, "unsupported reader operation")
	}
	p, err := r.s.store.policy.Compile(r.ctx, r.s.store.c, text, toks)
	if err != nil {
		return nil, &diagnostic{prepareError(toks, err)}
	}
	return &Prepared{owner: r, text: text, plan: p}, nil
}

// PlanRead is one schema/relation/column read recorded by SQLite's authorizer.
type PlanRead struct {
	Schema   string
	Relation string
	Column   string
}

// PlanFacts summarizes the read-only authorizer facts collected when preparing
// a statement on a managed Reader connection.
type PlanFacts struct {
	Reads       []PlanRead
	Schemas     []string
	TempObjects []string
	// Functions are the SQL functions the statement calls.
	Functions []string
	// Unserved are the record relations read that no owner serves here.
	Unserved []string
	Writes   bool
	DDL      bool
}

// Facts returns the authorizer read/write/DDL facts collected during Prepare.
func (p *Prepared) Facts() PlanFacts {
	if p == nil || p.plan == nil {
		return PlanFacts{}
	}
	p.owner.mu.Lock()
	defer p.owner.mu.Unlock()
	if p.owner.s == nil {
		return PlanFacts{}
	}
	out := PlanFacts{Functions: p.plan.Functions()}
	out.Writes = len(p.plan.Writes) > 0
	out.DDL = p.plan.DDL
	seenSchema := map[string]bool{}
	for obj, cols := range p.plan.Reads {
		sc := strings.ToLower(strings.TrimSpace(obj.DB))
		if sc == "" {
			sc = "main"
		}
		rel := strings.ToLower(strings.TrimSpace(obj.Name))
		if sc == "temp" {
			out.TempObjects = append(out.TempObjects, rel)
			continue
		}
		if !seenSchema[sc] {
			seenSchema[sc] = true
			out.Schemas = append(out.Schemas, sc)
		}
		if p.owner.s.records.Unserved(sc, rel) {
			out.Unserved = append(out.Unserved, rel)
		}
		if len(cols) == 0 {
			out.Reads = append(out.Reads, PlanRead{Schema: sc, Relation: rel})
			continue
		}
		for col := range cols {
			out.Reads = append(out.Reads, PlanRead{
				Schema:   sc,
				Relation: rel,
				Column:   strings.ToLower(strings.TrimSpace(col)),
			})
		}
	}
	slices.Sort(out.Schemas)
	slices.Sort(out.TempObjects)
	slices.Sort(out.Unserved)
	return out
}

// IncompleteEvidence reports whether any executed statement on this Reader
// observed incomplete semantic evidence.
func (r *Reader) IncompleteEvidence() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil {
		return false
	}
	return r.s.result.IncompleteEvidence
}

// Execute runs a previously prepared statement under the live invocation
// CopyState, refusing persistent writes if another connection read a
// non-persistable relation since Prepare.
func (p *Prepared) Execute(params Parameters) (*Cursor, error) {
	r := p.owner
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil {
		return nil, fail(Admission, "reader unavailable")
	}
	cur := &Cursor{owner: r, broker: r.s.store.in.Broker, roots: []string{r.s.store.leases["main"].RootID}, ready: make(chan struct{}), next: make(chan struct{}), row: make(chan []any), stop: make(chan struct{}), done: make(chan struct{})}
	r.active = cur
	go func() {
		defer close(cur.done)
		s := r.s
		s.reader = cur
		s.params = params
		defer func() { s.reader = nil; s.params = Parameters{}; s.bindings = nil; s.arguments = nil }()
		s.statements++
		if s.statements > MaxStatements {
			cur.err = &diagnostic{fail(BudgetExceeded, "statement count exceeded")}
			return
		}
		if err := s.store.leases["main"].Validate(r.ctx); err != nil {
			cur.err = &diagnostic{err}
			return
		}
		start := len(s.result.Evidence)
		err := s.askPlan(r.ctx, p.plan)
		if err == nil {
			err = sqlconn.MeterWithClock(r.ctx, s.store.c, sqlconn.StatementDeadline, s.deadlineAfter, func(ctx context.Context) error {
				return s.executePlan(ctx, p.plan)
			})
		}
		if err == nil {
			err = s.advancePrefix("sql", p.text, s.result.Evidence[start:])
		}
		if err != nil {
			cur.err = &diagnostic{&StatementError{Index: max(1, s.statements), Err: err}}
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
	if r.s == nil || r.active != nil {
		return fail(Admission, "reader unavailable")
	}
	if r.s.store.autocommit() {
		return r.s.store.leases["main"].Validate(r.ctx)
	}
	if err := r.s.statement(r.ctx, "ROLLBACK", []string{"ROLLBACK"}); err != nil {
		return &diagnostic{err}
	}
	return nil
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

// A request channel makes SQLite advance only at the caller's demand. The
// statement owner holds the normal meter and authorizer until cursor close.
type Cursor struct {
	owner      *Reader
	Columns    []string
	roots      []string
	broker     Broker
	fetch      sync.Mutex
	mu         sync.Mutex
	incomplete bool
	coverage   []recordsql.CoverageRecord
	ready      chan struct{}
	next       chan struct{}
	row        chan []any
	stop       chan struct{}
	done       chan struct{}
	once       sync.Once
	err        error
}

func (r *Reader) Execute(text string, params Parameters) (*Cursor, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil {
		return nil, fail(Admission, "reader unavailable")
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
	switch admit.Fold(toks[0]) {
	case ".", ";":
		return nil, fail(Unsupported, "unsupported reader operation")
	}
	cur := &Cursor{owner: r, broker: r.s.store.in.Broker, roots: []string{r.s.store.leases["main"].RootID}, ready: make(chan struct{}), next: make(chan struct{}), row: make(chan []any), stop: make(chan struct{}), done: make(chan struct{})}
	r.active = cur
	go func() {
		defer close(cur.done)
		s := r.s
		s.reader = cur
		s.params = params
		defer func() { s.reader = nil; s.params = Parameters{}; s.bindings = nil; s.arguments = nil }()
		if err := s.statement(r.ctx, text, toks); err != nil {
			cur.err = &diagnostic{err}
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
		if !rows.Next() {
			c.captureCoverage(c.owner.s.records.StatementCoverage())
			if err := rows.Err(); err != nil {
				return err
			}
			return c.Guard(func() error { return nil })
		}
		s := c.owner.s
		c.captureCoverage(s.records.StatementCoverage())
		if s.delivered >= maxRows {
			return fail(BudgetExceeded, "row limit")
		}
		values := make([]any, len(cols))
		args := make([]any, len(cols))
		for i := range args {
			args[i] = &values[i]
		}
		if err := rows.Scan(args...); err != nil {
			return err
		}
		if s.records.Untrusted() {
			s.copyState.MarkUntrusted()
		}
		if err := s.store.authorize(ctx, deps); err != nil {
			return err
		}
		s.delivered++
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-c.stop:
			c.owner.s.store.tracing = nil
			return nil
		case c.row <- values:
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
		return v, nil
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
