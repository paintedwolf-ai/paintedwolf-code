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

// ExecuteMany validates one write statement and executes it once per parameter
// set, stopping at the first failure and returning the cumulative row count.
func (r *Reader) ExecuteMany(text string, paramSets []Parameters) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.s == nil || r.active != nil {
		return 0, fail(Admission, "reader unavailable")
	}
	if len(text) > sqlconn.MaxSQL {
		return 0, fail(BudgetExceeded, "oversized SQL")
	}
	text = strings.TrimRight(text, " \t\n\f\r")
	toks, _, err := sqlconn.Lex(r.s.store.c, text)
	if err != nil || len(toks) == 0 {
		return 0, fail(Syntax, "invalid SQL")
	}
	switch admit.Fold(toks[0]) {
	case ".", ";", "attach", "detach":
		return 0, fail(Unsupported, "unsupported executemany operation")
	}
	if _, query, err := metadataQuery(toks); err != nil {
		return 0, &diagnostic{err}
	} else if query != "" {
		return 0, fail(Unsupported, "unsupported executemany operation")
	}
	s := r.s
	s.statements++
	if s.statements > MaxStatements {
		return 0, fail(BudgetExceeded, "statement count exceeded")
	}
	if err := s.store.leases["main"].Validate(r.ctx); err != nil {
		return 0, &diagnostic{err}
	}
	var total int64
	err = sqlconn.Meter(r.ctx, s.store.c, sqlconn.StatementDeadline, func(ctx context.Context) error {
		before := s.module.Declarations()
		p, err := s.store.policy.Compile(s.store.c, text, toks)
		if err == nil && before != s.module.Declarations() {
			p, err = s.store.policy.Compile(s.store.c, text, toks)
		}
		if err != nil {
			return prepareError(toks, err)
		}
		if p.Control != "" || p.Explain != 0 || len(p.Writes) == 0 {
			return fail(Unsupported, "executemany requires DML")
		}
		if len(paramSets) == 0 {
			return nil
		}
		defer func() { s.params = Parameters{}; s.bindings = nil; s.arguments = nil }()
		for _, params := range paramSets {
			if err := ctx.Err(); err != nil {
				return err
			}
			args, named, err := params.bind(p)
			if err != nil {
				return err
			}
			s.arguments, s.bindings = args, named
			if err := r.executeManyRow(ctx, p); err != nil {
				return err
			}
			total += s.changes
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
