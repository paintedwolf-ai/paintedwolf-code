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
	"time"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"modernc.org/sqlite"
)

func finalizeRunResult(stderr io.Writer, result Result, err error) (Result, error) {
	if err != nil {
		result.Status = 1
		err = &diagnostic{err}
		fmt.Fprintf(stderr, "sqlite3: %.512s\n", err.Error())
	} else if result.Partial() {
		result.Status = 3
	}
	return result, err
}

// Run executes one broker-bound invocation. Status 3 preserves incomplete
// evidence and prior commits. Any failure rolls back only the open unit.
func Run(ctx context.Context, in Invocation) (result Result, err error) {
	if in.Stdout == nil {
		in.Stdout = io.Discard
	}
	if in.Stderr == nil {
		in.Stderr = io.Discard
	}
	opts, err := Parse(in.Args)
	if err != nil {
		return finalizeRunResult(in.Stderr, result, classify(Unsupported, err))
	}
	s, err := openWorkspace(ctx, in, opts.Operand, opts.ReadOnly)
	if err != nil {
		return finalizeRunResult(in.Stderr, result, err)
	}
	return runOpenedSession(ctx, in, s, opts)
}

func runOpenedSession(ctx context.Context, in Invocation, s *session, opts Options) (result Result, err error) {
	if in.Stdout == nil {
		in.Stdout = io.Discard
	}
	if in.Stderr == nil {
		in.Stderr = io.Discard
	}
	defer func() {
		result, err = finalizeRunResult(in.Stderr, result, err)
	}()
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
			if s.records != nil && s.records.HasAnyAsk() {
				var buf []byte
				buf, err = io.ReadAll(io.LimitReader(in.Stdin, int64(sqlconn.MaxSQL*MaxStatements)+1))
				if err == nil && len(buf) > sqlconn.MaxSQL*MaxStatements {
					err = fail(BudgetExceeded, "script exceeds input limit")
				}
				if err == nil {
					err = s.precheckRecordsAsk(ctx, []string{string(buf)})
				}
				if err == nil {
					err = s.script(ctx, bytes.NewReader(buf))
				}
			} else {
				err = s.script(ctx, in.Stdin)
			}
		}
	} else {
		if s.records != nil && s.records.HasAnyAsk() {
			err = s.precheckRecordsAsk(ctx, opts.Statements)
		}
		if err == nil {
			for _, text := range opts.Statements {
				if err = s.script(ctx, strings.NewReader(text)); err != nil {
					break
				}
			}
		}
	}
	if errors.Is(err, errQuit) {
		err = nil
	}
	if err != nil {
		err = &StatementError{Index: max(1, s.statements), Err: err}
	}
	return s.result, err
}

var errQuit = errors.New("end of SQLite input")

type stmtClass int

const (
	stmtEmpty stmtClass = iota
	stmtAttach
	stmtMetadata
	stmtSQL
)

type stmtDispatch struct {
	class   stmtClass
	attach  attachRequest
	metaDB  string
	metaSQL string
}

// classifyStatement performs side-effect-free statement classification and
// static admission shared by preflight and execution.
func (s *session) classifyStatement(toks []string) (stmtDispatch, error) {
	if len(toks) == 0 || (len(toks) == 1 && toks[0] == ";") {
		return stmtDispatch{class: stmtEmpty}, nil
	}
	switch schema.Fold(toks[0]) {
	case "attach", "detach":
		req, err := s.admitAttach(toks)
		return stmtDispatch{class: stmtAttach, attach: req}, err
	}
	db, query, err := metadataQuery(toks)
	if err != nil {
		return stmtDispatch{class: stmtMetadata}, err
	}
	if query != "" {
		return stmtDispatch{class: stmtMetadata, metaDB: db, metaSQL: query}, nil
	}
	return stmtDispatch{class: stmtSQL}, nil
}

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
		d, err := s.classifyStatement(toks)
		if err != nil {
			return err
		}
		switch d.class {
		case stmtAttach:
			clear(s.store.evaluated)
			return s.executeAttach(ctx, d.attach)
		case stmtMetadata:
			return s.withTemp(ctx, func() error { return s.metadata(ctx, d.metaDB, d.metaSQL) })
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

// executePlan runs one compiled statement for the command and the guest reader.
func (s *session) executePlan(ctx context.Context, p *admit.Plan) error {
	if err := s.bind(p); err != nil {
		return err
	}
	if p.Control != "" {
		clear(s.store.evaluated)
		return s.control(ctx, p)
	}
	return s.step(ctx, p, func(ctx context.Context) error { return s.evaluate(ctx, p) })
}

// step opens the relation modules for one statement and runs fn in it.
func (s *session) step(ctx context.Context, p *admit.Plan, fn func(context.Context) error) error {
	s.module.Begin(ctx)
	defer s.module.End()
	s.records.BeginStatement(ctx, s.statements)
	defer s.records.End()
	s.records.SetReadColumns(recordReadColumns(p))
	defer func() { s.store.tracing = nil }()
	if len(p.Writes) != 0 {
		// Any write may add temp pages: its own, or the evidence the
		// host records for it.
		clear(s.store.evaluated)
		return s.withTemp(ctx, func() error { return fn(ctx) })
	}
	return fn(ctx)
}

// evaluate runs one admitted statement and records what it wrote.
func (s *session) evaluate(ctx context.Context, p *admit.Plan) error {
	deps, err := s.dependencies(ctx, p)
	if err != nil {
		return err
	}
	if err := s.settleWrite(ctx, p, deps, s.reader != nil); err != nil {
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
// transaction it opened. complete refuses a statement whose sources are not.
func (s *session) settleWrite(ctx context.Context, p *admit.Plan, deps proof, complete bool) error {
	metadataOnly := p.Explain != 0 || (len(p.Tokens) > 0 && strings.EqualFold(p.Tokens[0], "pragma"))
	nonPersistable := nonPersistableRelations(p, deps)
	var deferred []string
	if p.Persistent() {
		if copyErr := s.copyState.CheckWrite(persistentTarget(p), nonPersistable); copyErr != nil {
			return classify(RecordsCopyRefused, copyErr)
		}
	} else if !metadataOnly {
		for _, rel := range nonPersistable {
			if _, writable := s.store.policy.WritableRecords[rel]; writable {
				deferred = append(deferred, rel)
				continue
			}
			s.copyState.RecordRead(rel)
		}
	}
	if err := s.beginRequests(p, nonPersistable); err != nil {
		return err
	}
	if complete && deps.incomplete() {
		s.endRequests(ctx, p, false, ErrPartial)
		return ErrPartial
	}
	auto, err := s.beginWrite(ctx, p, deps)
	if err != nil {
		s.endRequests(ctx, p, false, err)
		return err
	}
	if p.Intent != "" && deps.incomplete() {
		return errors.New("incomplete edit selection")
	}
	err = s.write(ctx, p, deps, deferred)
	s.endRequests(ctx, p, auto, err)
	if err != nil {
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
// deferred names the writable record relations it reads, which count as read
// only when a row came from the host.
func (s *session) write(ctx context.Context, p *admit.Plan, deps proof, deferred []string) (err error) {
	if err := s.checkRecordsAsk(ctx, p); err != nil {
		return err
	}
	if s.store.isStaged() && p.Persistent() {
		if err := s.store.openStatement(ctx); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, s.store.closeStatement(ctx, err == nil)) }()
	}
	s.inStep = true
	execErr := s.execute(ctx, p, deps)
	s.inStep = false
	if s.pendingRollback {
		s.pendingRollback = false
		s.rollbackUncommitted(ctx)
	}
	if !p.HasRequestWrites() {
		for _, rel := range deferred {
			if s.records.ReadBaseRows(rel) {
				s.copyState.RecordRead(rel)
			}
		}
	}
	if execErr != nil {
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
	for _, cov := range s.records.StatementCoverage() {
		deps.add(Source{Root: cov.RootID, Snapshot: cov.Snapshot, Relation: string(cov.Entry.Relation), Reason: string(cov.Entry.Reason)})
		s.result.Coverage = append(s.result.Coverage, cov.Entry)
	}
	if len(s.records.StatementCoverageReads()) > 0 {
		if err := s.mergeCoverageReads(deps); err != nil {
			return err
		}
		if err := s.store.authorize(ctx, deps); err != nil {
			return err
		}
	}
	if p.Persistent() && p.Intent == "" {
		// The gaps a read reported while it ran belong to the commit too.
		s.store.tx.mark(deps)
		s.store.tx.writes++
		if !p.DDL {
			s.store.tx.affected += s.changes
		}
	}
	if p.HasRequestWrites() {
		s.store.tx.writes++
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

type recordsAskGroup struct {
	reach *recordrelations.Reach
	kinds []recordrelations.Kind
	rels  []recordrelations.Name
}

func (s *session) collectRecordsAsk(p *admit.Plan, order *[]*recordrelations.Reach, groups map[*recordrelations.Reach]*recordsAskGroup) {
	if s == nil || s.records == nil || p == nil || len(p.Reads) == 0 {
		return
	}
	for obj := range p.Reads {
		reach := s.records.Reach(strings.ToLower(obj.DB))
		if reach == nil {
			continue
		}
		meta, ok := recordrelations.Lookup(obj.Name)
		if !ok || !reach.NeedsApproval(meta.Kind) {
			continue
		}
		g := groups[reach]
		if g == nil {
			g = &recordsAskGroup{reach: reach}
			groups[reach] = g
			*order = append(*order, reach)
		}
		g.kinds = append(g.kinds, meta.Kind)
		g.rels = append(g.rels, meta.Name)
	}
}

var errPreflightStop = errors.New("preflight stop")

// precheckRecordsAsk combines known ask demand across reachable, bounded
// statements in one invocation before statement 1 executes. It shares the
// exact side-effect-free dot and metadata validation with execution and
// enforces the same statement budget (MaxStatements), byte limits, lease
// validation, cancellation, and statement meter so unreachable or rejected
// statements never trigger approval prompts.
func (s *session) precheckRecordsAsk(ctx context.Context, scripts []string) error {
	if s == nil || s.records == nil || !s.records.HasAnyAsk() {
		return nil
	}
	var order []*recordrelations.Reach
	groups := map[*recordrelations.Reach]*recordsAskGroup{}
	planned := 0
	stopped := false
	for _, script := range scripts {
		if stopped {
			break
		}
		err := s.scanScript(ctx, strings.NewReader(script),
			func(line string) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				_, present, parseErr := s.parseDot(line)
				if !present {
					if parseErr != nil {
						return errPreflightStop
					}
					return nil
				}
				planned++
				if planned > MaxStatements {
					return errPreflightStop
				}
				if err := s.store.leases["main"].Validate(ctx); err != nil {
					return err
				}
				if parseErr != nil {
					return errPreflightStop
				}
				return nil
			},
			func(text string, toks []string) error {
				if err := ctx.Err(); err != nil {
					return err
				}
				if len(toks) == 0 || (len(toks) == 1 && toks[0] == ";") {
					return nil
				}
				planned++
				if planned > MaxStatements {
					return errPreflightStop
				}
				if err := s.store.leases["main"].Validate(ctx); err != nil {
					return err
				}
				d, err := s.classifyStatement(toks)
				if err != nil {
					return errPreflightStop
				}
				switch d.class {
				case stmtEmpty, stmtMetadata:
					return nil
				case stmtAttach:
					// A valid ATTACH/DETACH alters attached schemas and cannot
					// be modeled without peer opens or effects; defer dependent
					// demand to runtime.
					return errPreflightStop
				}
				var p *admit.Plan
				compileErr := sqlconn.MeterWithClock(ctx, s.store.c, sqlconn.StatementDeadline, s.deadlineAfter, func(context.Context) error {
					before := s.module.Declarations()
					var err error
					p, err = s.store.policy.Compile(s.store.c, text, toks)
					if err == nil && before != s.module.Declarations() {
						p, err = s.store.policy.Compile(s.store.c, text, toks)
					}
					return err
				})
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if compileErr != nil {
					return errPreflightStop
				}
				s.collectRecordsAsk(p, &order, groups)
				return nil
			},
		)
		if errors.Is(err, errPreflightStop) {
			stopped = true
			continue
		}
		if err != nil {
			if ctx.Err() != nil || Kind(err) == BudgetExceeded || Kind(err) == Stale {
				return err
			}
			stopped = true
		}
	}
	for _, reach := range order {
		g := groups[reach]
		if err := reach.CheckAskScope(ctx, g.kinds, g.rels); err != nil {
			return err
		}
	}
	return nil
}

// checkRecordsAsk enforces ask approval rules once per statement across every
// record relation the planned statement reads, before any backing reader runs.
func (s *session) checkRecordsAsk(ctx context.Context, p *admit.Plan) error {
	if s == nil || s.records == nil || p == nil || len(p.Reads) == 0 {
		return nil
	}
	var order []*recordrelations.Reach
	groups := map[*recordrelations.Reach]*recordsAskGroup{}
	s.collectRecordsAsk(p, &order, groups)
	for _, reach := range order {
		g := groups[reach]
		if err := reach.CheckAskScope(ctx, g.kinds, g.rels); err != nil {
			return err
		}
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
	if err := sqlconn.Authorize(s.store.c, s.store.check(p)); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, sqlconn.Authorize(s.store.c, nil)) }()
	// Catalog writes and receipt inserts share this connection. Restore
	// the user-visible SQLite counters before every user statement, even
	// when it reads them through a view or inside another expression.
	var colInfo []sqlite.ColumnInfo
	if err := sqlconn.Access(s.store.c, func(raw sqlconn.Control) error {
		raw.RestoreStatementEffects(s.changes, s.rowID)
		raw.SetStatementColumns(func(info []sqlite.ColumnInfo) { colInfo = info })
		return nil
	}); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, sqlconn.Access(s.store.c, func(raw sqlconn.Control) error {
			raw.SetStatementColumns(nil)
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
	credit := planRowCredit(p, colInfo, s.records.BoundTableAliases)
	delivery := rowDelivery{emit: func(b []byte, mappings []toolcontract.StreamSourceMapping) error {
		return s.emit(ctx, deps, b, mappings)
	}}
	out, err := s.opts.render(ctx, rows, maxOutput-s.bytes, maxRows-s.delivered, &delivery, &credit)
	// Stream all completed rows, including a final partial batch or JSON
	// terminator. A failed write is never retried by flush.
	if streamErr := errors.Join(err, delivery.flush()); streamErr != nil {
		if credit.active() {
			credit.noteCut()
		}
		if len(credit.uncredited) > 0 {
			s.result.UncreditedRecordReads = append(s.result.UncreditedRecordReads, credit.uncredited...)
		}
		return streamErr
	}
	s.delivered += out.rows
	if out.truncated {
		s.store.tracing = nil
		if len(p.Writes) > 0 {
			return errors.New("truncated write output")
		}
		credit.noteCut()
		s.result.OutputTruncated = true
		s.records.RecordDeliveryTruncation("output_truncated")
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: statement=%d truncated_output=true\n", s.statements)
	}
	if len(credit.uncredited) > 0 {
		s.result.UncreditedRecordReads = append(s.result.UncreditedRecordReads, credit.uncredited...)
	}
	return nil
}
func (s *session) emit(ctx context.Context, deps proof, b []byte, mappings []toolcontract.StreamSourceMapping) error {
	if len(b) == 0 {
		return nil
	}
	if len(b) > maxOutput-s.bytes {
		return fail(BudgetExceeded, "delivery limit exceeded")
	}
	if s.store.tx.dirty {
		return s.hold(ctx, deps, b, mappings)
	}
	if err := s.mergeCoverageReads(deps); err != nil {
		return err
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
	chunkBase := int64(s.bytes)
	n, err := s.store.in.Stdout.Write(admitted)
	s.bytes += n
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	if len(mappings) > 0 {
		if err == nil {
			if recorder, ok := s.store.in.Stdout.(sourceMappingRecorder); ok {
				for _, m := range mappings {
					m.OutputStartByte += chunkBase
					m.OutputEndByte += chunkBase
					if m.OutputStartByte >= 0 && m.OutputEndByte > m.OutputStartByte && m.OutputEndByte <= int64(s.bytes) {
						_ = recorder.RecordSourceMapping(m)
					}
				}
			}
		} else if pinRecorder, ok := s.store.in.Stdout.(interface {
			RecordEmittedPin(toolcontract.SourcePin)
		}); ok {
			for _, m := range mappings {
				pinRecorder.RecordEmittedPin(m.Source)
			}
		}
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
