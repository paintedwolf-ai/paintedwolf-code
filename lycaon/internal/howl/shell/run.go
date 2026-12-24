package shell

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

// Run executes one broker-bound invocation. Status 3 preserves incomplete
// evidence and prior commits. Any failure rolls back only the open unit.
func Run(ctx context.Context, in Invocation) (result Result, err error) {
	if in.Stdout == nil {
		in.Stdout = io.Discard
	}
	if in.Stderr == nil {
		in.Stderr = io.Discard
	}
	defer func() {
		if err != nil {
			result.Status = 1
			err = &diagnostic{err}
			var stmt *StatementError
			if errors.As(err, &stmt) {
				fmt.Fprintf(in.Stderr, "sqlite3: status=1 statement=%d kind=%s\n", stmt.Index, Kind(err))
			} else {
				fmt.Fprintf(in.Stderr, "sqlite3: status=1 kind=%s\n", Kind(err))
			}
		} else if result.Partial() {
			result.Status = 3
		}
	}()
	opts, err := Parse(in.Args)
	if err != nil {
		return result, classify(Unsupported, err)
	}
	s, err := openWorkspace(ctx, in, opts.Operand, opts.ReadOnly)
	if err != nil {
		return result, err
	}
	defer func() {
		closeErr := s.close(ctx)
		if closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	pending := s.store.deliverIntents(ctx)
	if err := s.checkDelivery(ctx); err != nil {
		return s.result, errors.Join(err, pending)
	}
	if pending != nil {
		return s.result, pending
	}
	s.opts = opts
	s.bindings = map[string]any{}
	s.deadlineAfter = in.DeadlineAfter
	if len(opts.Statements) == 0 {
		if in.Stdin != nil {
			err = s.script(ctx, in.Stdin)
		}
	} else {
		for _, text := range opts.Statements {
			if err = s.script(ctx, strings.NewReader(text)); err != nil {
				break
			}
		}
	}
	if errors.Is(err, errQuit) {
		err = nil
	} else if err != nil {
		err = &StatementError{Index: max(1, s.statements), Err: err}
	}
	return s.result, err
}

var errQuit = errors.New("end of SQLite input")

func (s *session) statement(ctx context.Context, text string, toks []string) error {
	if len(toks) == 0 || len(toks) == 1 && toks[0] == ";" {
		return nil
	}
	s.statements++
	if s.statements > MaxStatements {
		return fail(BudgetExceeded, "statement count exceeded")
	}
	if err := s.store.leases["main"].Validate(ctx); err != nil {
		return err
	}
	start := len(s.result.Evidence)
	err := s.meter(ctx, func(ctx context.Context) error {
		switch schema.Fold(toks[0]) {
		case "attach", "detach":
			clear(s.store.evaluated)
			return s.attach(ctx, toks)
		}
		if db, query, err := metadataQuery(toks); err != nil {
			return err
		} else if query != "" {
			return s.withTemp(ctx, func() error { return s.metadata(ctx, db, query) })
		}
		before := s.module.Declarations()
		p, err := s.store.policy.Compile(ctx, s.store.c, text, toks)
		// On first connect SQLite also authorizes primary key reads from the
		// module's trusted schema declaration. Reprepare after declarations
		// settle to distinguish those from actual SQL dependencies.
		if err == nil && before != s.module.Declarations() {
			p, err = s.store.policy.Compile(ctx, s.store.c, text, toks)
		}
		if err != nil {
			return prepareError(toks, err)
		}
		if err := s.bind(p); err != nil {
			return err
		}
		if p.Control != "" {
			clear(s.store.evaluated)
			return s.control(ctx, p)
		}
		s.module.Begin(ctx)
		defer s.module.End()
		defer func() { s.store.tracing = nil }()
		if len(p.Writes) != 0 {
			// Any write may add temp pages: its own, or the evidence the
			// host records for it.
			clear(s.store.evaluated)
			return s.withTemp(ctx, func() error { return s.evaluate(ctx, p) })
		}
		return s.evaluate(ctx, p)
	})
	if err == nil {
		return s.advancePrefix("sql", text, s.result.Evidence[start:])
	}
	if s.statements == 1 && len(s.opts.Statements) == 1 && strings.TrimSpace(text) == strings.TrimSpace(s.opts.Statements[0]) && Kind(err) == UnknownObject {
		return s.lookupFailure(toks, err)
	}
	return err
}

// meter bounds one statement. The statements of one command share a deadline;
// time spent waiting for its input does not count. A program's connection
// gives each statement its own.
func (s *session) meter(ctx context.Context, fn func(context.Context) error) error {
	limit := sqlconn.StatementDeadline
	if s.reader == nil {
		limit -= s.spent
		if limit <= 0 {
			return context.DeadlineExceeded
		}
		start := time.Now()
		defer func() { s.spent += time.Since(start) }()
	}
	return sqlconn.MeterWithClock(ctx, s.store.c, limit, s.deadlineAfter, fn)
}

// evaluate runs one admitted statement and records what it wrote.
func (s *session) evaluate(ctx context.Context, p *admit.Plan) error {
	deps, err := s.dependencies(ctx, p)
	if err != nil {
		return err
	}
	if s.reader != nil && deps.incomplete() {
		return ErrPartial
	}
	if err := s.settleWrite(ctx, p, deps); err != nil {
		return err
	}
	s.store.retainViews()
	stmt := StatementResult{Index: s.statements}
	if reason := s.result.recordSources(deps); reason != "" {
		stmt.Status = 3
		stmt.IncompleteEvidence = true
		stmt.UnresolvedCalls = s.unresolved
		stmt.LimitedFiles = s.limited
		stmt.LimitedUnscoped = s.unscoped
		s.result.UnresolvedCalls += s.unresolved
		s.result.LimitedFiles += s.limited
		s.result.LimitedUnscoped = s.result.LimitedUnscoped || s.unscoped
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: statement=%d incomplete_evidence=%s%s\n", s.statements, reason, EvidenceNote(s.unresolved, s.limited))
	}
	s.result.Statements = append(s.result.Statements, stmt)
	return nil
}

// settleWrite runs one statement inside the transaction it needs, committing
// an implicit one. A failed staged statement also gives up the implicit
// transaction it opened.
func (s *session) settleWrite(ctx context.Context, p *admit.Plan, deps proof) error {
	auto, err := s.beginWrite(ctx, p, deps)
	if err != nil {
		return err
	}
	if p.Intent != "" && deps.incomplete() {
		return errors.New("incomplete edit selection")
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
	return nil
}

// write runs one statement and its bookkeeping. A staged write also runs
// inside its own savepoint, so a statement over quota leaves no effect.
func (s *session) write(ctx context.Context, p *admit.Plan, deps proof) (err error) {
	if s.store.isStaged() && p.Persistent() {
		if err := s.store.openStatement(ctx); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, s.store.closeStatement(ctx, err == nil)) }()
	}
	if err := s.execute(ctx, p, deps); err != nil {
		return err
	}
	if p.Persistent() && p.Intent == "" {
		s.store.tx.writes++
		if !p.DDL {
			s.store.tx.affected += s.changes
		}
	}
	if p.Intent != "" {
		if err := s.stageIntent(ctx, p.Intent, deps); err != nil {
			return err
		}
	}
	if p.Explain == 0 && len(p.Writes) != 0 {
		if err := s.store.record(ctx, p, deps); err != nil {
			return err
		}
	}
	if s.store.isStaged() && p.Persistent() {
		return s.store.chargeStatement(ctx, deps)
	}
	return nil
}

func (s *session) execute(ctx context.Context, p *admit.Plan, deps proof) (err error) {
	if err := sqlconn.Authorize(s.store.c, s.store.check(p)); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, sqlconn.Authorize(s.store.c, nil)) }()
	// Catalog writes and receipt inserts share this connection. Restore
	// the user-visible SQLite counters before every user statement, even
	// when it reads them through a view or inside another expression.
	if err := sqlconn.Access(s.store.c, func(raw sqlconn.Control) error {
		raw.RestoreStatementEffects(s.changes, s.rowID)
		return nil
	}); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, sqlconn.Access(s.store.c, func(raw sqlconn.Control) error {
			s.changes, s.rowID = raw.StatementEffects()
			return nil
		}))
	}()
	rows, err := s.store.c.QueryContext(ctx, p.SQL, s.arguments...)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	if s.reader != nil {
		return s.reader.consume(ctx, rows, deps)
	}
	delivery := rowDelivery{emit: func(b []byte) error { return s.emit(ctx, deps, b) }}
	out, err := s.opts.render(ctx, rows, maxOutput-s.bytes, maxRows-s.delivered, &delivery)
	// Stream all completed rows, including a final partial batch or JSON
	// terminator. A failed write is never retried by flush.
	if streamErr := errors.Join(err, delivery.flush()); streamErr != nil {
		return streamErr
	}
	s.delivered += out.rows
	if out.truncated {
		s.store.tracing = nil
		if len(p.Writes) > 0 {
			return errors.New("truncated write output")
		}
		s.result.OutputTruncated = true
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: statement=%d truncated_output=true\n", s.statements)
	}
	return nil
}
func (s *session) emit(ctx context.Context, deps proof, b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if len(b) > maxOutput-s.bytes {
		return fail(BudgetExceeded, "delivery limit exceeded")
	}
	if s.store.tx.dirty {
		return s.hold(ctx, deps, b)
	}
	var admitted []byte
	err := s.store.in.Broker.Guard(ctx, deps.roots(s.store.leases["main"].RootID), func() error {
		admitted = bytes.Clone(b)
		return nil
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := s.store.in.Stdout.Write(admitted)
	s.bytes += n
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	return err
}

func (s *session) bind(p *admit.Plan) error {
	if s.reader != nil {
		var err error
		s.arguments, s.bindings, err = s.params.bind(p)
		return err
	}
	s.arguments = make([]any, len(p.Params))
	for i, name := range p.Params {
		if len(name) > 1 && strings.ContainsAny(name[:1], ":@$") {
			s.arguments[i] = sql.Named(name[1:], s.bindings[name])
		}
	}
	return nil
}
