package shell

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
)

func isDMLToken(tok string) bool {
	switch admit.Fold(tok) {
	case "insert", "update", "delete", "replace":
		return true
	default:
		return false
	}
}

func isActualDML(toks []string, p *admit.Plan) bool {
	return len(toks) > 0 && isDMLToken(toks[0]) && !p.DDL && p.Control == "" && p.Explain == 0 && len(p.Writes) > 0
}

func beginClause(mode string) (string, error) {
	switch mode {
	case "":
		return "BEGIN", nil
	case "DEFERRED", "IMMEDIATE", "EXCLUSIVE":
		return "BEGIN " + mode, nil
	default:
		return "", fail(Unsupported, "invalid isolation level")
	}
}

// InTransaction reports whether the connection currently has an open transaction.
func (r *Reader) InTransaction() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.s != nil && !r.s.store.autocommit()
}

// UncommittedWrites reports persistent write statements in the currently open
// transaction that have not been committed.
func (r *Reader) UncommittedWrites() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.s.store.autocommit() {
		return 0
	}
	return r.s.store.tx.writes
}

// Begin opens a transaction in the given SQLite mode if the connection is in
// autocommit mode.
func (r *Reader) Begin(mode string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil {
		return fail(Admission, "reader unavailable")
	}
	return r.beginLocked(mode)
}

// BeginImplicitMode opens CPython's legacy implicit transaction before DML
// using the configured isolation mode.
func (r *Reader) BeginImplicitMode(text, mode string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil {
		return fail(Admission, "reader unavailable")
	}
	if len(text) > sqlconn.MaxSQL {
		return fail(BudgetExceeded, "oversized SQL")
	}
	if _, err := beginClause(mode); err != nil {
		return err
	}
	toks, _, err := sqlconn.Lex(r.s.store.c, text)
	if err != nil || len(toks) == 0 {
		return fail(Syntax, "invalid SQL")
	}
	if !isDMLToken(toks[0]) {
		return nil
	}
	return r.beginLocked(mode)
}

func (r *Reader) beginLocked(mode string) error {
	clause, err := beginClause(mode)
	if err != nil {
		return err
	}
	if !r.s.store.autocommit() {
		return r.s.store.leases["main"].Validate(r.ctx)
	}
	if err := r.s.store.leases["main"].Validate(r.ctx); err != nil {
		return &diagnostic{err}
	}
	if (mode == "IMMEDIATE" || mode == "EXCLUSIVE") && !r.s.store.policy.ReadOnly {
		if err := r.s.store.acquireWriter(r.ctx); err != nil {
			return &diagnostic{err}
		}
	}
	if _, err := r.s.store.c.ExecContext(r.ctx, clause); err != nil {
		r.s.store.releaseWriter()
		return &diagnostic{err}
	}
	return nil
}

// ManyStmt holds one compiled, DML-validated statement for row-by-row
// executemany stepping without iterator read-ahead.
type ManyStmt struct {
	owner *Reader
	plan  *admit.Plan
}

// OpenMany validates one DML statement for executemany, charging a single
// statement slot and rejecting non-DML statements (including DDL and SELECT)
// independently of the guest wrapper.
func (r *Reader) OpenMany(text string) (*ManyStmt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.openManyLocked(text)
}

func (r *Reader) openManyLocked(text string) (*ManyStmt, error) {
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
		return nil, fail(Unsupported, "unsupported executemany operation")
	}
	if _, query, err := metadataQuery(toks); err != nil {
		return nil, &diagnostic{err}
	} else if query != "" {
		return nil, fail(Unsupported, "unsupported executemany operation")
	}
	s := r.s
	s.statements++
	if s.statements > MaxStatements {
		return nil, fail(BudgetExceeded, "statement count exceeded")
	}
	if err := s.store.leases["main"].Validate(r.ctx); err != nil {
		return nil, &diagnostic{err}
	}
	var plan *admit.Plan
	err = sqlconn.Meter(r.ctx, s.store.c, sqlconn.StatementDeadline, func(_ context.Context) error {
		before := s.module.Declarations()
		p, err := s.store.policy.Compile(s.store.c, text, toks)
		if err == nil && before != s.module.Declarations() {
			p, err = s.store.policy.Compile(s.store.c, text, toks)
		}
		if err != nil {
			return prepareError(toks, err)
		}
		if !isActualDML(toks, p) {
			return fail(Unsupported, "executemany requires DML")
		}
		plan = p
		return nil
	})
	if err != nil {
		return nil, &diagnostic{err}
	}
	return &ManyStmt{owner: r, plan: plan}, nil
}

// Step executes one parameter set against the prepared DML statement.
func (m *ManyStmt) Step(params Parameters) (int64, error) {
	r := m.owner
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil || m.plan == nil {
		return 0, fail(Admission, "reader unavailable")
	}
	if err := r.s.store.leases["main"].Validate(r.ctx); err != nil {
		return 0, &diagnostic{err}
	}
	var changes int64
	err := sqlconn.Meter(r.ctx, r.s.store.c, sqlconn.StatementDeadline, func(ctx context.Context) error {
		return r.stepManyLocked(ctx, m.plan, params, &changes)
	})
	if err != nil {
		return 0, &diagnostic{err}
	}
	return changes, nil
}

// Close releases the prepared executemany statement.
func (m *ManyStmt) Close() { m.plan = nil }

func (r *Reader) stepManyLocked(ctx context.Context, p *admit.Plan, params Parameters, changes *int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s := r.s
	defer func() { s.params = Parameters{}; s.bindings = nil; s.arguments = nil }()
	args, named, err := params.bind(p)
	if err != nil {
		return err
	}
	s.arguments, s.bindings = args, named
	if err := r.executeManyRow(ctx, p); err != nil {
		return err
	}
	*changes = s.changes
	return nil
}

// ExecuteMany validates one DML statement and executes it once per parameter
// set, stopping at the first failure and returning the cumulative row count.
func (r *Reader) ExecuteMany(text string, paramSets []Parameters) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, err := r.openManyLocked(text)
	if err != nil {
		return 0, err
	}
	defer m.Close()
	if len(paramSets) == 0 {
		return 0, nil
	}
	var total int64
	err = sqlconn.Meter(r.ctx, r.s.store.c, sqlconn.StatementDeadline, func(ctx context.Context) error {
		for _, params := range paramSets {
			var n int64
			if err := r.stepManyLocked(ctx, m.plan, params, &n); err != nil {
				return err
			}
			total += n
		}
		return nil
	})
	if err != nil {
		return total, &diagnostic{err}
	}
	return total, nil
}

func (r *Reader) executeManyRow(ctx context.Context, p *admit.Plan) error {
	s := r.s
	s.module.Begin(ctx)
	defer s.module.End()
	defer func() { s.store.tracing = nil }()
	clear(s.store.evaluated)
	deps, err := s.dependencies(ctx, p)
	if err != nil {
		return err
	}
	if deps.incomplete() {
		return ErrPartial
	}
	auto, err := s.beginWrite(ctx, p, deps)
	if err != nil {
		return err
	}
	if err := s.write(ctx, p, deps); err != nil {
		if auto {
			return errors.Join(err, s.abandonStaged(ctx))
		}
		return err
	}
	if auto {
		if err := s.finish(ctx, "COMMIT"); err != nil {
			return errors.Join(err, s.abandonStaged(ctx))
		}
	}
	s.store.retainViews()
	return nil
}
