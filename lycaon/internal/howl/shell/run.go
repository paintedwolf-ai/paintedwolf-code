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

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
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
	if err == nil && (s.store.tx.dirty || len(s.records.StagedRequests()) != 0 || s.module.HasStagedEdits()) {
		err = fail(UncommittedTransaction, "input ended before commit")
	}
	if err != nil {
		s.store.in.Records.explainRefusal(s.store.policy.Reach, err)
		err = s.stopped(ctx, err)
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
		return reached(hardening.BoundStatements, MaxStatements)
	}
	if err := s.store.usable(); err != nil {
		return err
	}
	if err := s.store.leases["main"].Validate(ctx); err != nil {
		return err
	}
	given := text
	text, toks, secret, err := s.storedText(text, toks)
	if err != nil {
		return err
	}
	err = s.meter(ctx, func(ctx context.Context) error {
		switch admit.Fold(toks[0]) {
		case "attach", "detach":
			req, err := s.admitAttach(toks)
			if err != nil {
				return err
			}
			clear(s.store.evaluated)
			return s.executeAttach(ctx, req)
		}
		db, query, err := metadataQuery(toks)
		if err != nil {
			return err
		}
		if query != "" {
			s.result.didOther = true
			return s.withTemp(ctx, func() error { return s.metadata(ctx, db, query) })
		}
		p, err := s.store.compile(ctx, text, toks)
		if err != nil {
			var ref *admit.Refusal
			if errors.As(err, &ref) && ref.NotAvailable != nil {
				return s.wrapFailedDatabase(err, ref.Database)
			}
			return s.compileError(ctx, given, toks, err)
		}
		if secret && !p.HasRequestWrites() {
			return s.misplacedSecret()
		}
		if p.HasRequestWrites() {
			s.result.changedRecords = true
		} else if p.Control == "" {
			s.result.didOther = true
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

// meter bounds one statement. The statements of one command share a deadline;
// time spent waiting for its input does not count. A program's connection
// gives each statement its own.
func (s *session) meter(ctx context.Context, fn func(context.Context) error) error {
	limit := sqlconn.StatementDeadline
	if s.reader == nil {
		limit -= s.spent
		if limit <= 0 {
			return &hardening.Limit{Time: sqlconn.StatementDeadline}
		}
		start := time.Now()
		defer func() { s.spent += time.Since(start) }()
	}
	return sqlconn.MeterLimit(ctx, s.store.c, limit, fn)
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
	read := api.CommandDatabaseStatement{Index: s.statements}
	deps, left, err := s.executeBound(ctx, p, &read)
	if err != nil {
		return err
	}
	s.report(deps, left, read)
	return nil
}

// executeBound runs one statement whose parameters are bound, also each time a
// program repeats it with others.
func (s *session) executeBound(ctx context.Context, p *admit.Plan, read *api.CommandDatabaseStatement) (deps proof, left omissions, err error) {
	// A change to records goes on to the store, which takes back both rows when
	// it is a second one that ends or parks the turn.
	if s.store.in.Records != nil && !p.HasRequestWrites() {
		if err := s.store.in.Records.call.AfterTurnEnd(); err != nil {
			return nil, left, recordFailure(err)
		}
	}
	s.module.Begin(ctx)
	defer s.module.End()
	s.records.BeginStatement(ctx, s.statements)
	defer s.records.End()
	s.records.SetReadColumns(recordReadColumns(s.store.policy, p))
	s.records.SetStated(s.statedText(p))
	defer func() { s.store.tracing = nil }()
	if len(p.Writes) == 0 {
		return s.evaluate(ctx, p, read)
	}
	// Any write may add temp pages: its own, or the evidence the
	// host records for it.
	clear(s.store.evaluated)
	err = s.withTemp(ctx, func() error {
		deps, left, err = s.evaluate(ctx, p, read)
		return err
	})
	return deps, left, err
}

// evaluate runs one admitted statement and records what it wrote.
func (s *session) evaluate(ctx context.Context, p *admit.Plan, read *api.CommandDatabaseStatement) (proof, omissions, error) {
	var none omissions
	deps, left, err := sourceDiscovery{store: &s.store, module: s.module, records: s.records, bindings: s.bindings}.find(ctx, p)
	if err != nil {
		return nil, none, err
	}
	metadataOnly := p.Explain != 0 || (len(p.Tokens) > 0 && strings.EqualFold(p.Tokens[0], "pragma"))
	nonPersistable := nonPersistableRelations(s.store.policy, p, deps)
	var deferredRecordReads []string
	if p.Persistent() {
		if copyErr := s.copyState.CheckWrite(persistentTarget(p), nonPersistable, !s.store.in.WrittenOut); copyErr != nil {
			return nil, none, s.takeBack(ctx, classify(RecordsCopyRefused, copyErr))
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
	if s.program && deps.incomplete() {
		return nil, none, ErrPartial
	}
	if err := checkNewNames(p); err != nil {
		return nil, none, err
	}
	s.empty = false
	if err := s.perform(ctx, p, deps, deferredRecordReads, read); err != nil {
		return nil, none, err
	}
	if s.empty {
		s.noteUnlistedValues(p)
	}
	s.store.retainViews()
	if read != nil {
		read.Missing = missingEvidence(s.records.StatementCoverage(), deps)
	}
	return deps, left, nil
}

// report adds what one statement read and left out to the result.
func (s *session) report(deps proof, left omissions, read api.CommandDatabaseStatement) {
	stmt := StatementResult{Index: s.statements, Read: read}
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
}

// perform runs one admitted statement in the open transaction, or in one of its
// own.
func (s *session) perform(ctx context.Context, p *admit.Plan, deps proof, deferredRecordReads []string, read *api.CommandDatabaseStatement) error {
	return s.transact(ctx, func(own bool) error {
		if err := s.admitWrite(ctx, p, deps, own); err != nil {
			return err
		}
		if err := s.beginRequests(p); err != nil {
			return err
		}
		if err := s.beginCodeWrites(p); err != nil {
			return err
		}
		err := s.write(ctx, p, deps, deferredRecordReads, read)
		err = s.endCodeWrites(ctx, p, own, err)
		return s.endRequests(ctx, p, own, err)
	})
}

// write runs one statement and its bookkeeping. A staged write also runs
// inside its own savepoint, so a statement over quota leaves no effect.
func (s *session) write(ctx context.Context, p *admit.Plan, deps proof, deferredRecordReads []string, read *api.CommandDatabaseStatement) (err error) {
	if s.store.isStaged() && p.Persistent() {
		if err := s.store.openStatement(ctx); err != nil {
			return err
		}
		defer func() { err = errors.Join(err, s.store.closeStatement(ctx, err == nil)) }()
	}
	if err := s.executeReporting(ctx, p, deps, deferredRecordReads, read); err != nil {
		return err
	}
	if p.Persistent() {
		// The gaps a read reported while it ran belong to the commit too.
		s.store.tx.mark(deps)
		s.store.tx.writes++
		if !p.DDL {
			s.store.tx.affected += s.connected.changes
		}
	}
	if p.Explain == 0 && len(p.Writes) != 0 {
		if err := s.store.record(ctx, p, deps); err != nil {
			return err
		}
		if err := s.connected.noteTemp(ctx, &s.store, p); err != nil {
			return err
		}
	}
	if s.store.isStaged() && p.Persistent() {
		return s.store.chargeStatement(ctx, deps)
	}
	return nil
}

// executeReporting runs p and adds what its record reads reported to deps and
// to the result.
func (s *session) executeReporting(ctx context.Context, p *admit.Plan, deps proof, deferredRecordReads []string, read *api.CommandDatabaseStatement) error {
	returnsRows, err := s.execute(ctx, p, deps, read)
	if !returnsRows {
		deferredRecordReads = nonPersistableExcludingTargets(deferredRecordReads, p.RequestWrites)
	}
	for _, rel := range deferredRecordReads {
		if s.records.ReadSavedRows(rel) {
			s.copyState.RecordRead(rel)
		}
	}
	if s.records.Untrusted() {
		s.result.Untrusted = true
		s.copyState.MarkUntrusted()
	}
	if err != nil {
		if cause := s.module.Failure(); cause != nil {
			return errors.Join(cause, err)
		}
		if cause := s.records.Failure(); cause != nil {
			cause = s.wrapFailedDatabase(cause, s.records.FailureAlias())
			return errors.Join(cause, err)
		}
		return err
	}
	if s.module.LinesPartial() {
		deps.add(Source{Root: s.leaseRoot("main"), Relation: "lines", Reason: "incomplete lines"})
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

// execute runs one statement and reports whether it hands rows to the program,
// as a SELECT and a RETURNING list do.
func (s *session) execute(ctx context.Context, p *admit.Plan, deps proof, read *api.CommandDatabaseStatement) (returnsRows bool, err error) {
	if err := sqlconn.Authorize(s.store.c, s.store.check(p)); err != nil {
		return false, err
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
		return false, err
	}
	defer func() {
		err = errors.Join(err, sqlconn.Access(s.store.c, func(raw sqlconn.Control) error {
			raw.SetStatementColumns(nil)
			s.connected.changes, s.connected.rowID = raw.StatementEffects()
			return nil
		}))
	}()
	s.result.Ran = true
	rows, err := s.store.query(ctx, p, s.records, s.arguments)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	returnsRows = len(colInfo) > 0
	if s.reader != nil {
		return returnsRows, s.reader.consume(ctx, rows, deps)
	}
	plans := planRows(p, s.store.policy, colInfo, s.records.BoundTableAliases, s.module.LookupTextSpan, read)
	credit := &plans.credit
	root := s.leaseRoot(credit.servedBy)
	delivery := rowDelivery{emit: func(b []byte, mappings []toolcontract.StreamSourceMapping) error {
		return s.emit(ctx, deps, b, rowSources{root, mappings})
	}}
	out, err := s.opts.render(ctx, rows, s.output.room(), s.output.rowsLeft(), &delivery, &plans)
	// Stream all completed rows, including a final partial batch or JSON
	// terminator. A failed write is never retried by flush.
	if streamErr := errors.Join(err, delivery.flush()); streamErr != nil {
		if credit.active() {
			credit.noteCut()
		}
		s.noteUncredited(credit.uncredited)
		return returnsRows, streamErr
	}
	s.countRows(out.rows)
	s.empty = out.rows == 0 && !out.truncated
	s.noteShownEnds(plans, out.rows)
	if read != nil {
		read.Rows = out.rows
		read.Totals = credit.tally.totals()
	}
	if out.truncated {
		s.store.tracing = nil
		if len(p.Writes) > 0 {
			return returnsRows, errors.New("truncated write output")
		}
		credit.noteCut()
		s.result.OutputTruncated = true
		if read != nil {
			read.OutputCut = true
		}
		s.records.RecordDeliveryTruncation("output_truncated")
		fmt.Fprintf(s.store.in.Stderr, "sqlite3: statement=%d truncated_output=true\n", s.statements)
	}
	s.noteUncredited(credit.uncredited)
	if read != nil {
		for _, u := range credit.uncredited {
			// OutputCut states a cut; the rows before it kept their credit.
			if u.Reason != UncreditedCut {
				read.Uncredited = append(read.Uncredited, api.CommandRelationGap{Relation: u.Relation, Reason: u.Reason})
			}
		}
	}
	return returnsRows, nil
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
		return reached(hardening.BoundOutput, maxOutput)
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
			if m.Source.SourceID != "" && strings.HasPrefix(m.Source.SourceID, "record:") {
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
