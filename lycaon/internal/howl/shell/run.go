package shell

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
			fmt.Fprintf(in.Stderr, "sqlite3: %.512s\n", err.Error())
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
	if in.RecoveryStore != nil && in.RequestSettler != nil {
		if _, recErr := RecoverReservations(ctx, in.RecoveryStore, in.RequestSettler); recErr != nil {
			pending = errors.Join(pending, recErr)
		}
	}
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
	}
	if s.reqState != nil && s.store.in.RequestSettler != nil {
		endOutcomes, endErr := s.reqState.SettleInvocationEnd(context.WithoutCancel(ctx), s.store.in.RequestSettler)
		if len(endOutcomes) > 0 {
			s.result.RequestCommits = append(s.result.RequestCommits, endOutcomes...)
		}
		if endErr != nil {
			err = errors.Join(err, endErr)
		}
	}
	if err != nil {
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
	err := sqlconn.MeterWithClock(ctx, s.store.c, sqlconn.StatementDeadline, s.deadlineAfter, func(ctx context.Context) error {
		switch admit.Fold(toks[0]) {
		case "attach", "detach":
			clear(s.store.evaluated)
			return s.attach(ctx, toks)
		}
		if db, query, err := metadataQuery(toks); err != nil {
			return err
		} else if query != "" {
			return s.metadata(ctx, db, query)
		}
		before := s.module.Declarations()
		p, err := s.store.policy.Compile(s.store.c, text, toks)
		// On first connect SQLite also authorizes primary key reads from the
		// module's trusted schema declaration. Reprepare after declarations
		// settle to distinguish those from actual SQL dependencies.
		if err == nil && before != s.module.Declarations() {
			p, err = s.store.policy.Compile(s.store.c, text, toks)
		}
		if err != nil {
			return prepareError(toks, err)
		}
		return s.executePlan(ctx, p)
	})
	if err == nil {
		return s.advancePrefix("sql", text, s.result.Evidence[start:])
	}
	if s.statements == 1 && len(s.opts.Statements) == 1 && strings.TrimSpace(text) == strings.TrimSpace(s.opts.Statements[0]) && Kind(err) == UnknownObject {
		return s.lookupFailure(toks, err)
	}
	return err
}

func (s *session) executePlan(ctx context.Context, p *admit.Plan) error {
	if err := s.bind(p); err != nil {
		return err
	}
	if p.Control != "" {
		clear(s.store.evaluated)
		return s.control(ctx, p)
	}
	s.module.Begin(ctx)
	defer s.module.End()
	s.records.Begin(ctx)
	defer s.records.End()
	s.records.SetReadColumns(recordReadColumns(p))
	defer func() { s.store.tracing = nil }()
	if len(p.Writes) != 0 {
		clear(s.store.evaluated)
	}
	deps, err := s.dependencies(ctx, p)
	if err != nil {
		return err
	}
	metadataOnly := p.Explain != 0 || (len(p.Tokens) > 0 && strings.EqualFold(p.Tokens[0], "pragma"))
	nonPersistable := nonPersistableRelations(p, deps)
	var deferredRecordReads []string
	if p.Persistent() {
		if copyErr := s.copyState.CheckWrite(persistentTarget(p), nonPersistable); copyErr != nil {
			return classify(RecordsCopyRefused, copyErr)
		}
	} else if !metadataOnly {
		for _, rel := range nonPersistable {
			if _, writable := s.store.policy.WritableRecords[rel]; writable {
				deferredRecordReads = append(deferredRecordReads, rel)
				continue
			}
			s.copyState.RecordRead(rel)
		}
	}
	if p.HasRequestWrites() {
		extNonPersistable := nonPersistableExcludingTargets(nonPersistable, p.RequestWrites)
		if copyErr := s.checkRequestWriteCopyPreStep(p, extNonPersistable); copyErr != nil {
			return copyErr
		}
		s.records.SetCopyCheck(func(relation string, cols []string, vals map[string]any) error {
			return s.copyState.CheckHostRequest(HostRequest{Table: relation, Columns: cols, Payload: vals}, s.store.in.IsMintedID, extNonPersistable)
		})
		defer s.records.SetCopyCheck(nil)
	}
	if s.reader != nil && deps.incomplete() {
		return ErrPartial
	}
	auto, err := s.beginWrite(ctx, p, deps)
	if err != nil {
		return err
	}
	if p.Intent != "" && deps.incomplete() {
		return errors.New("incomplete edit selection")
	}
	s.inStep = true
	execErr := s.execute(ctx, p, deps)
	s.inStep = false
	if s.pendingRollback {
		s.pendingRollback = false
		s.rollbackUncommitted(ctx)
	}
	if !metadataOnly && !p.HasRequestWrites() {
		for _, rel := range deferredRecordReads {
			if s.records.ReadBaseRows(rel) {
				s.copyState.RecordRead(rel)
			}
		}
	}
	if execErr != nil {
		if auto && p.HasRequestWrites() {
			s.rollbackUncommitted(ctx)
		}
		if s.records.Untrusted() {
			s.result.Untrusted = true
			s.copyState.MarkUntrusted()
		}
		if cause := s.records.Failure(); cause != nil {
			return errors.Join(cause, execErr)
		}
		return execErr
	}
	if s.records.Untrusted() {
		s.result.Untrusted = true
		s.copyState.MarkUntrusted()
	}
	if p.Persistent() && !p.DDL && p.Intent == "" {
		s.store.tx.affected += s.changes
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
	if auto {
		if err := s.finish(ctx, "COMMIT"); err != nil {
			return err
		}
	}
	s.store.retainViews()
	if reason := s.result.recordSources(deps); reason != "" {
		s.result.UnresolvedCalls += s.unresolved
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: statement %d: incomplete evidence: %.120s%s\n", s.statements, reason, UnresolvedNote(s.unresolved))
	}
	return nil
}

func recordReadColumns(p *admit.Plan) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for o, cols := range p.Reads {
		if _, ok := recordrelations.Lookup(o.Name); !ok {
			continue
		}
		dst := out[o.Name]
		if dst == nil {
			dst = map[string]bool{}
			out[o.Name] = dst
		}
		for c := range cols {
			dst[c] = true
		}
	}
	return out
}

func nonPersistableRelations(p *admit.Plan, deps proof) []string {
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if seen[name] {
			return
		}
		if rel, ok := recordrelations.Lookup(name); ok && !rel.Persistable {
			seen[name] = true
			out = append(out, string(rel.Name))
		}
	}
	for o := range p.Reads {
		add(o.Name)
	}
	for _, src := range deps {
		add(src.Relation)
	}
	slices.Sort(out)
	return out
}

func nonPersistableExcludingTargets(rels []string, targets map[admit.Object]bool) []string {
	if len(rels) == 0 || len(targets) == 0 {
		return rels
	}
	targetNames := make(map[string]bool, len(targets))
	for o := range targets {
		targetNames[o.Name] = true
	}
	var out []string
	for _, r := range rels {
		if !targetNames[r] {
			out = append(out, r)
		}
	}
	return out
}

func persistentTarget(p *admit.Plan) string {
	var names []string
	for o := range p.Writes {
		if o.DB == "main" {
			names = append(names, o.Name)
		}
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

func (s *session) execute(ctx context.Context, p *admit.Plan, deps proof) (err error) {
	if err := sqlconn.Authorize(s.store.c, p.Check); err != nil {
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
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: statement %d: output truncated\n", s.statements)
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
