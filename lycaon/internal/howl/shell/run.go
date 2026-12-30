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
	"github.com/lycaon/lycaon/internal/toolcontract"
	"modernc.org/sqlite"
)

func finalizeRunResult(ctx context.Context, stderr io.Writer, result Result, err error) (Result, error) {
	if err != nil {
		result.Status = 1
		err = &diagnostic{stopped(ctx, err)}
		var stmt *StatementError
		if errors.As(err, &stmt) {
			fmt.Fprintf(stderr, "sqlite3: status=1 statement=%d kind=%s\n", stmt.Index, Kind(err))
		} else {
			fmt.Fprintf(stderr, "sqlite3: status=1 kind=%s\n", Kind(err))
		}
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
		return finalizeRunResult(ctx, in.Stderr, result, classify(Unsupported, err))
	}
	s, err := openWorkspace(ctx, in, opts.Operand, opts.ReadOnly)
	if err != nil {
		return finalizeRunResult(ctx, in.Stderr, result, err)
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
		result, err = finalizeRunResult(ctx, in.Stderr, result, err)
	}()
	defer func() {
		closeErr := s.close(ctx)
		if closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	if err := s.checkDelivery(ctx); err != nil {
		return s.result, err
	}
	if ctx.Err() != nil {
		return s.result, ctx.Err()
	}
	s.opts = opts
	s.bindings = map[string]any{}
	if len(opts.Statements) == 0 {
		if in.Stdin != nil {
			if s.records.HasAnyAsk() {
				var buf []byte
				buf, err = io.ReadAll(io.LimitReader(in.Stdin, int64(sqlconn.MaxSQL*MaxStatements)+1))
				if err == nil && len(buf) > sqlconn.MaxSQL*MaxStatements {
					err = fail(BudgetExceeded, "script exceeds input limit")
				}
				if err == nil {
					s.scripts = []string{string(buf)}
					err = s.script(ctx, bytes.NewReader(buf))
				}
			} else {
				err = s.script(ctx, in.Stdin)
			}
		}
	} else {
		s.scripts = opts.Statements
		for _, text := range opts.Statements {
			if err = s.script(ctx, strings.NewReader(text)); err != nil {
				break
			}
		}
	}
	if errors.Is(err, errQuit) {
		err = nil
	}
	if err == nil && s.store.tx.dirty {
		err = fail(UncommittedTransaction, "input ended before commit")
	}
	if err != nil {
		err = s.stopped(ctx, err)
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
	switch admit.Fold(toks[0]) {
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
	if err := s.askAhead(ctx, text, toks); err != nil {
		return err
	}
	err := sqlconn.Meter(ctx, s.store.c, func(ctx context.Context) error {
		d, err := s.classifyStatement(toks)
		if err != nil {
			return err
		}
		switch d.class {
		case stmtEmpty:
			return nil
		case stmtAttach:
			clear(s.store.evaluated)
			return s.executeAttach(ctx, d.attach)
		case stmtMetadata:
			return s.withTemp(ctx, func() error { return s.metadata(ctx, d.metaDB, d.metaSQL) })
		}
		p, err := s.store.policy.Compile(ctx, s.store.c, text, toks)
		if err != nil {
			var ref *admit.Refusal
			if errors.As(err, &ref) && ref.NotAvailable != nil {
				return s.wrapFailedDatabase(prepareError(toks, err), ref.Database)
			}
			return prepareError(toks, err)
		}
		return s.executePlan(ctx, p)
	})
	if err == nil {
		return nil
	}
	if s.statements == 1 && len(s.opts.Statements) == 1 && strings.TrimSpace(text) == strings.TrimSpace(s.opts.Statements[0]) && Kind(err) == UnknownObject {
		return s.lookupFailure(toks, err)
	}
	return err
}

// executePlan runs one compiled statement for the command and the guest reader.
func (s *session) executePlan(ctx context.Context, p *admit.Plan) error {
	if err := s.requireApproval(p); err != nil {
		return err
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
	s.records.BeginStatement(ctx, s.statements)
	defer s.records.End()
	s.records.SetReadColumns(recordReadColumns(s.store.policy, p))
	s.records.SetStated(s.statedText(p))
	defer func() { s.store.tracing = nil }()
	if len(p.Writes) != 0 {
		// Any write may add temp pages: its own, or the evidence the
		// host records for it.
		clear(s.store.evaluated)
		return s.withTemp(ctx, func() error { return s.evaluate(ctx, p) })
	}
	return s.evaluate(ctx, p)
}

// evaluate runs one admitted statement and records what it wrote.
func (s *session) evaluate(ctx context.Context, p *admit.Plan) error {
	deps, left, err := sourceDiscovery{store: &s.store, module: s.module, records: s.records, bindings: s.bindings}.find(ctx, p)
	if err != nil {
		return err
	}
	metadataOnly := p.Explain != 0 || (len(p.Tokens) > 0 && strings.EqualFold(p.Tokens[0], "pragma"))
	nonPersistable := nonPersistableRelations(s.store.policy, p, deps)
	if p.Persistent() {
		if copyErr := s.copyState.CheckWrite(persistentTarget(p), nonPersistable); copyErr != nil {
			return s.takeBack(ctx, classify(RecordsCopyRefused, copyErr))
		}
	} else if !metadataOnly {
		for _, rel := range nonPersistable {
			s.copyState.RecordRead(rel)
		}
	}
	if s.reader != nil && deps.incomplete() {
		return ErrPartial
	}
	if err := checkNewNames(p); err != nil {
		return err
	}
	if err := s.transact(ctx, func(own bool) error {
		if err := s.admitWrite(ctx, p, deps, own); err != nil {
			return err
		}
		if err := s.executeReporting(ctx, p, deps); err != nil {
			return err
		}
		if p.Persistent() {
			// The gaps a read reported while it ran belong to the commit too.
			s.store.tx.mark(deps)
		}
		if p.Explain == 0 && len(p.Writes) != 0 {
			if err := s.store.record(ctx, p, deps); err != nil {
				return err
			}
			return s.connected.noteTemp(ctx, &s.store, p)
		}
		return nil
	}); err != nil {
		return err
	}
	s.store.retainViews()
	stmt := StatementResult{Index: s.statements}
	if reason := s.result.recordSources(deps); reason != "" {
		stmt.Status = 3
		stmt.IncompleteEvidence = true
		stmt.UnresolvedCalls = left.unresolved
		stmt.LimitedFiles = left.limited
		stmt.LimitedUnscoped = left.unscoped
		s.result.UnresolvedCalls += left.unresolved
		s.result.LimitedFiles += left.limited
		s.result.LimitedUnscoped = s.result.LimitedUnscoped || left.unscoped
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: statement=%d incomplete_evidence=%s%s\n", s.statements, reason, EvidenceNote(left.unresolved, left.limited))
	}
	s.result.Statements = append(s.result.Statements, stmt)
	return nil
}

// executeReporting runs p and adds what its record reads reported to deps and
// to the result.
func (s *session) executeReporting(ctx context.Context, p *admit.Plan, deps proof) error {
	err := s.execute(ctx, p, deps)
	if s.records.Untrusted() {
		s.result.Untrusted = true
		s.copyState.MarkUntrusted()
	}
	if err != nil {
		if cause := s.records.Failure(); cause != nil {
			cause = s.wrapFailedDatabase(cause, s.records.FailureAlias())
			return errors.Join(cause, err)
		}
		return err
	}
	for _, cov := range s.records.StatementCoverage() {
		deps.add(Source{Root: cov.RootID, Snapshot: cov.Snapshot, Relation: string(cov.Entry.Relation), Reason: string(cov.Entry.Reason)})
		s.result.Coverage = append(s.result.Coverage, cov.Entry)
		s.result.CoverageTable = s.coverageTable()
	}
	if len(s.records.StatementCoverageReads()) == 0 {
		return nil
	}
	if err := deps.addCoverage(s.records.StatementCoverageReads()); err != nil {
		return err
	}
	return s.store.authorize(ctx, deps)
}

func (s *session) wrapFailedDatabase(err error, alias string) error {
	if err == nil {
		return nil
	}
	var target DatabaseTarget
	if lease := s.store.leases[alias]; lease != nil {
		target = DatabaseTarget{Records: lease.Records, RootID: lease.RootID}
	}
	return &failedDatabaseError{cause: err, target: target}
}

func recordReadColumns(policy admit.Policy, p *admit.Plan) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for o, cols := range p.Reads {
		if _, ok := policy.Record(o.DB, o.Name); !ok {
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

// nonPersistableRelations lists the relations whose text p may not save. A saved
// or TEMP object holds one when its recorded sources do, whatever its name.
func nonPersistableRelations(policy admit.Policy, p *admit.Plan, deps proof) []string {
	seen := map[string]bool{}
	var out []string
	add := func(rel recordrelations.Relation, ok bool) {
		if ok && !rel.Persistable && !seen[string(rel.Name)] {
			seen[string(rel.Name)] = true
			out = append(out, string(rel.Name))
		}
	}
	for o := range p.Reads {
		add(policy.Record(o.DB, o.Name))
	}
	for _, src := range deps {
		add(recordrelations.Lookup(src.Relation))
	}
	slices.Sort(out)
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
	var colInfo []sqlite.ColumnInfo
	if err := sqlconn.Access(s.store.c, func(raw sqlconn.Control) error {
		raw.RestoreStatementEffects(s.connected.changes, s.connected.rowID)
		raw.SetStatementColumns(func(info []sqlite.ColumnInfo) { colInfo = info })
		return nil
	}); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, sqlconn.Access(s.store.c, func(raw sqlconn.Control) error {
			raw.SetStatementColumns(nil)
			s.connected.changes, s.connected.rowID = raw.StatementEffects()
			return nil
		}))
	}()
	s.result.Ran = true
	rows, err := s.store.c.QueryContext(ctx, p.SQL, s.arguments...)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	if s.reader != nil {
		return s.reader.consume(ctx, rows, deps)
	}
	credit := planRowCredit(p, colInfo, s.records.BoundTableAliases)
	root := s.leaseRoot(credit.servedBy)
	delivery := rowDelivery{emit: func(b []byte, mappings []toolcontract.StreamSourceMapping) error {
		return s.emit(ctx, deps, b, rowSources{root, mappings})
	}}
	out, err := s.opts.render(ctx, rows, s.output.room(), s.output.rowsLeft(), &delivery, &credit)
	// Stream all completed rows, including a final partial batch or JSON
	// terminator. A failed write is never retried by flush.
	if streamErr := errors.Join(err, delivery.flush()); streamErr != nil {
		if credit.active() {
			credit.noteCut()
		}
		s.noteUncredited(credit.uncredited)
		return streamErr
	}
	s.countRows(out.rows)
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
	s.noteUncredited(credit.uncredited)
	return nil
}

// coverageTable is how this session's statements name the table of record gaps.
// Unqualified, coverage is the source graph's unless the main database has none.
func (s *session) coverageTable() string {
	switch aliases := s.records.BoundTableAliases("coverage"); {
	case len(aliases) == 0:
		return ""
	case slices.Contains(aliases, "main"):
		return "coverage"
	default:
		return aliases[0] + ".coverage"
	}
}

// leaseRoot is the root key of the database attached as alias.
func (s *session) leaseRoot(alias string) string {
	if l := s.store.leases[alias]; l != nil {
		return l.RootID
	}
	return ""
}

func (s *session) noteUncredited(reads []UncreditedRecordRead) {
	for _, read := range reads {
		read.Root = s.leaseRoot(read.servedBy)
		s.result.UncreditedRecordReads = append(s.result.UncreditedRecordReads, read)
	}
}

func (s *session) emit(ctx context.Context, deps proof, b []byte, sources rowSources) error {
	if len(b) == 0 {
		return nil
	}
	if len(b) > s.output.room() {
		return fail(BudgetExceeded, "delivery limit exceeded")
	}
	if s.store.tx.dirty {
		return s.hold(ctx, deps, b, sources)
	}
	if err := deps.addCoverage(s.records.StatementCoverageReads()); err != nil {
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
	chunkBase := int64(s.output.delivered.bytes)
	n, err := s.store.in.Stdout.Write(admitted)
	s.output.delivered.bytes += n
	if err == nil && n != len(b) {
		return io.ErrShortWrite
	}
	if err != nil {
		return err
	}
	if recorder, ok := s.store.in.Stdout.(sourceMappingRecorder); ok {
		for _, m := range sources.mappings {
			if m.Source.SourceID != "" {
				s.result.RecordPins = append(s.result.RecordPins, RecordPin{Source: m.Source, Root: sources.root})
			}
			m.OutputStartByte += chunkBase
			m.OutputEndByte += chunkBase
			if m.OutputStartByte >= 0 && m.OutputEndByte > m.OutputStartByte && m.OutputEndByte <= int64(s.output.delivered.bytes) {
				_ = recorder.RecordSourceMapping(m)
			}
		}
	}
	return nil
}

// statedText returns the text values the statement contains, as literals or
// parameters.
func (s *session) statedText(p *admit.Plan) map[string]bool {
	out := map[string]bool{}
	for _, token := range p.Tokens {
		if len(token) > 1 && token[0] == '\'' {
			out[strings.ReplaceAll(token[1:len(token)-1], "''", "'")] = true
		}
	}
	for _, value := range s.arguments {
		if named, ok := value.(sql.NamedArg); ok {
			value = named.Value
		}
		if text, ok := value.(string); ok {
			out[text] = true
		}
	}
	return out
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
