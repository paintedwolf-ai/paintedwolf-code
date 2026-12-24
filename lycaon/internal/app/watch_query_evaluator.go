package app

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/hostzone"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

type appWatchEvaluatorConfig struct {
	hostDB      *db.Store
	clock       watch.Clock
	catalog     sqlshape.CatalogView
	open        func(ctx context.Context, route queryengine.RouteContext) (*watchSource, error)
	liveResolve func(ctx context.Context, sub *queryengine.Subscription) (queryengine.RouteContext, error)
}

// appWatchQueryEvaluator authorizes and evaluates watch statements through the
// recipient's ordinary managed read path, and holds the revisions of stores
// that live in memory.
type appWatchQueryEvaluator struct {
	appWatchEvaluatorConfig

	obsMu        sync.Mutex
	obsRevisions map[observedStore]int64
	obsWake      func(store, sessionID string)
}

// observedStore names an in-memory store, or one session's part of it.
type observedStore struct{ store, session string }

var _ queryengine.SourceEvaluator = (*appWatchQueryEvaluator)(nil)

func newAppWatchQueryEvaluator(cfg appWatchEvaluatorConfig) *appWatchQueryEvaluator {
	return &appWatchQueryEvaluator{
		appWatchEvaluatorConfig: cfg,
		obsRevisions:            map[observedStore]int64{},
	}
}

// OnObserved sets the callback for an observed store that advanced.
func (e *appWatchQueryEvaluator) OnObserved(fn func(store, sessionID string)) {
	e.obsMu.Lock()
	e.obsWake = fn
	e.obsMu.Unlock()
}

// ObservedStoreAdvanced raises an in-memory store to a revision, for one
// session or, with an empty session, for all of them.
func (e *appWatchQueryEvaluator) ObservedStoreAdvanced(store, sessionID string, revision int64) {
	key := observedStore{store: store, session: sessionID}
	e.obsMu.Lock()
	advanced := revision > e.obsRevisions[key]
	if advanced {
		e.obsRevisions[key] = revision
	}
	wake := e.obsWake
	e.obsMu.Unlock()
	if advanced && wake != nil {
		wake(store, sessionID)
	}
}

// openReader opens the recipient's databases for one statement.
func (e *appWatchQueryEvaluator) openReader(ctx context.Context, route queryengine.RouteContext, req sqlshape.AnalyzeRequest) (*watchReader, error) {
	source, err := e.open(ctx, route)
	if err != nil {
		return nil, err
	}
	return source.read(ctx, req.Database, req.Attached)
}

// Authorize compiles the statement on the recipient's managed connection and
// looks up the kinds of the rows it names by ID.
func (e *appWatchQueryEvaluator) Authorize(ctx context.Context, route queryengine.RouteContext, req sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
	if route.SessionID == "" || route.OwnerID == "" || route.VisibilityFingerprint == "" {
		return sqlshape.AuthorizerFacts{}, queryengine.ErrAuthorityRevoked
	}
	reader, err := e.openReader(ctx, route, req)
	if errors.Is(err, shell.ErrUnknownName) {
		return sqlshape.AuthorizerFacts{CompileError: err.Error()}, nil
	}
	if err == nil {
		defer func() { _ = reader.Close() }()
		var facts sqlshape.AuthorizerFacts
		if _, facts, err = prepareWatch(reader, req.SQL); err == nil {
			if analysis, _ := sqlshape.Analyze(req, e.catalog, facts); analysis != nil && len(analysis.BoundIDs) > 0 {
				facts.IDKinds, err = reader.idKinds(analysis.BoundIDs)
			}
		}
		if err == nil {
			return facts, nil
		}
	}
	err = watchReadError(ctx, err)
	if evalErr := (*queryengine.EvalError)(nil); errors.As(err, &evalErr) {
		return sqlshape.AuthorizerFacts{CompileError: evalErr.Message}, nil
	}
	return sqlshape.AuthorizerFacts{}, err
}

// prepareWatch compiles a statement and reports its read set. A relation the
// recipient may not read, or that no owner serves here, is withheld.
func prepareWatch(reader *watchReader, statement string) (*shell.Prepared, sqlshape.AuthorizerFacts, error) {
	prepared, err := reader.Prepare(statement)
	if denied, ok := shell.RecordsDenied(err); ok {
		return nil, sqlshape.AuthorizerFacts{Compiled: true, Withheld: []string{string(denied.Relation)}}, nil
	}
	if err != nil {
		return nil, sqlshape.AuthorizerFacts{}, err
	}
	plan := prepared.Facts()
	if plan.Writes || plan.DDL {
		return nil, sqlshape.AuthorizerFacts{CompileError: "watch statements only read"}, nil
	}
	facts := sqlshape.AuthorizerFacts{Compiled: true, Schemas: plan.Schemas, TempObjects: plan.TempObjects, Functions: plan.Functions, Withheld: plan.Unserved}
	for _, read := range plan.Reads {
		facts.Reads = append(facts.Reads, sqlshape.AuthorizerRead(read))
	}
	return prepared, facts, nil
}

// query runs one statement to its end and returns its columns and rows.
func (r *watchReader) query(prepared *shell.Prepared, args ...any) ([]string, [][]any, error) {
	cursor, err := prepared.Execute(shell.Parameters{Positional: args})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = cursor.Close() }()
	var rows [][]any
	for {
		row, err := cursor.Next()
		if err != nil {
			return nil, nil, err
		}
		if row == nil {
			return cursor.Columns, rows, nil
		}
		if len(rows) == queryengine.MaxEvaluationRows {
			return nil, nil, &queryengine.EvalError{Code: queryengine.EvalErrBudget, Limit: "rows", Message: "evaluation exceeded maximum row budget"}
		}
		rows = append(rows, row)
	}
}

// positions reads the revision of every input.
func (e *appWatchQueryEvaluator) positions(ctx context.Context, sessionID string, inputs []sqlshape.RevisionInput) (queryengine.PositionVector, error) {
	pos := queryengine.NewPositionVector()
	for _, input := range inputs {
		key := queryengine.StoreKey{Database: input.Database, Store: input.Store, Table: input.Table}
		switch {
		case input.Contract == sqlshape.ContractClock:
		case input.Contract == sqlshape.ContractObserved:
			pos.Entries[key] = e.observedRevision(input.Store, sessionID)
		case input.Database == queryengine.HostStoreDatabase:
			revision, err := e.hostRevision(ctx, input.Table)
			if err != nil {
				return pos, err
			}
			pos.Entries[key] = revision
		default:
			return pos, fmt.Errorf("no owner records revisions of %s in %s", input.Table, input.Database)
		}
	}
	return pos, nil
}

// observedRevision grows whenever the store advances for every session or for
// this one.
func (e *appWatchQueryEvaluator) observedRevision(store, sessionID string) int64 {
	e.obsMu.Lock()
	defer e.obsMu.Unlock()
	return e.obsRevisions[observedStore{store: store}] + e.obsRevisions[observedStore{store: store, session: sessionID}]
}

func (e *appWatchQueryEvaluator) hostRevision(ctx context.Context, table string) (int64, error) {
	row := e.hostDB.QueryRowContext(ctx, `SELECT revision FROM watch_table_revisions WHERE table_name = ?1`, table)
	var revision int64
	if err := row.Scan(&revision); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("read revision of %s: %w", table, err)
	}
	return revision, nil
}

// occurrenceSource names the relation and columns that order an occurrence
// statement's rows.
type occurrenceSource struct {
	relation, sequence, epoch string
	open                      *sqlshape.SinceOpenSpec
	// zone is set for generated rows, which have no other bounds than time.
	zone *time.Location
}

func (e *appWatchQueryEvaluator) occurrenceSource(analysis *sqlshape.Analysis, epoch string) (occurrenceSource, error) {
	if len(analysis.ReadRelations) == 0 {
		return occurrenceSource{}, errors.New("occurrence statement reads no relation")
	}
	schema, name := splitQualifiedRel(analysis.ReadRelations[0])
	spec, ok := e.catalog.LookupRelation(schema, name)
	if !ok || spec.OccurrenceKey == "" {
		return occurrenceSource{}, fmt.Errorf("occurrence metadata unavailable for %s.%s", schema, name)
	}
	source := occurrenceSource{relation: quoteRelation(analysis.ReadRelations[0]), sequence: spec.OccurrenceKey, epoch: spec.EpochColumn, open: spec.SinceOpen}
	if spec.Generated {
		var err error
		_, source.zone, err = questionrelations.Zone(cmp.Or(analysis.GeneratedZone, epoch, hostzone.Name()))
		if err != nil {
			return occurrenceSource{}, err
		}
	}
	return source, nil
}

// occurrenceWatermark reads an occurrence relation's bounds through the same
// managed reader as its rows.
func (r *watchReader) occurrenceWatermark(source occurrenceSource, now time.Time) (queryengine.OccurrenceWatermark, error) {
	var mark queryengine.OccurrenceWatermark
	if source.zone != nil {
		return queryengine.OccurrenceWatermark{Epoch: source.zone.String(), LatestSeq: questionrelations.LastDueMinute(source.zone, now)}, nil
	}
	sequence := quoteSQLIdent(source.sequence)
	epoch := "NULL"
	if source.epoch != "" {
		epoch = quoteSQLIdent(source.epoch)
	}
	for _, end := range []struct {
		order string
		into  *int64
	}{{"ASC", &mark.OldestRetainedSeq}, {"DESC", &mark.LatestSeq}} {
		prepared, err := r.Prepare("SELECT " + sequence + ", " + epoch + " FROM " + source.relation + " ORDER BY " + sequence + " " + end.order + " LIMIT 1")
		if err != nil {
			return mark, err
		}
		_, rows, err := r.query(prepared)
		if err != nil {
			return mark, err
		}
		if len(rows) == 1 {
			*end.into, _ = rows[0][0].(int64)
			mark.Epoch, _ = rows[0][1].(string)
		}
	}
	return mark, nil
}

// openOccurrences lists the occurrences whose state row is still open.
func (r *watchReader) openOccurrences(source occurrenceSource) ([]int64, error) {
	open := source.open
	prepared, err := r.Prepare("SELECT " + quoteSQLIdent(source.sequence) + " FROM " + source.relation +
		" WHERE kind = ? AND " + quoteSQLIdent(open.StateKey) + " IN (SELECT id FROM " + quoteSQLIdent(open.StateRelation) + " WHERE state = ?)")
	if err != nil {
		return nil, err
	}
	_, rows, err := r.query(prepared, open.EventKind, open.OpenState)
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, row := range rows {
		if sequence, ok := row[0].(int64); ok {
			out = append(out, sequence)
		}
	}
	return out, nil
}

// watchWatermark is an opened registration watermark. Only an occurrence
// statement needs its managed reader.
type watchWatermark struct {
	evaluator *appWatchQueryEvaluator
	sessionID string
	analysis  *sqlshape.Analysis
	reader    *watchReader
	source    occurrenceSource
	since     sqlshape.Since
}

// OpenWatermark opens the managed connection an occurrence watermark reads.
func (e *appWatchQueryEvaluator) OpenWatermark(ctx context.Context, route queryengine.RouteContext, req sqlshape.AnalyzeRequest, analysis *sqlshape.Analysis) (queryengine.WatermarkSource, error) {
	mark := &watchWatermark{evaluator: e, sessionID: route.SessionID, analysis: analysis, since: req.Since}
	if analysis.Mode != sqlshape.ModeOccurrence {
		return mark, nil
	}
	var err error
	if mark.source, err = e.occurrenceSource(analysis, ""); err != nil {
		return nil, err
	}
	if mark.reader, err = e.openReader(ctx, route, req); err != nil {
		return nil, watchReadError(ctx, err)
	}
	return mark, nil
}

func (m *watchWatermark) Read(ctx context.Context) (queryengine.PositionVector, queryengine.OccurrenceWatermark, error) {
	pos, err := m.evaluator.positions(ctx, m.sessionID, m.analysis.RevisionInputs)
	if err != nil || m.reader == nil {
		return pos, queryengine.OccurrenceWatermark{}, err
	}
	mark, err := m.reader.occurrenceWatermark(m.source, m.evaluator.clock.Now())
	if err == nil && m.since == sqlshape.SinceOpen {
		mark.OpenSeqs, err = m.reader.openOccurrences(m.source)
	}
	if err != nil {
		return pos, queryengine.OccurrenceWatermark{}, fmt.Errorf("read occurrence watermark of %s: %w", m.source.relation, watchReadError(ctx, err))
	}
	if m.reader.IncompleteEvidence() {
		return pos, queryengine.OccurrenceWatermark{}, fmt.Errorf("%w: occurrence watermark of %s is incomplete", queryengine.ErrAuthorityOutage, m.source.relation)
	}
	return pos, mark, nil
}

func (m *watchWatermark) Close() error {
	if m.reader == nil {
		return nil
	}
	return m.reader.Close()
}

// Evaluate re-admits and runs a statement on the recipient's managed
// connection. Revisions and occurrence bounds are read before the rows, so a
// row written meanwhile is seen again rather than skipped.
func (e *appWatchQueryEvaluator) Evaluate(ctx context.Context, route queryengine.RouteContext, sub *queryengine.Subscription) (queryengine.EvalSnapshot, error) {
	if sub == nil || sub.Analysis == nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: "missing subscription analysis"}
	}
	clock := &questionrelations.Clock{Now: e.clock.Now(), Since: sub.AnchorTime}
	ctx = questionrelations.WithClock(ctx, clock)
	reader, err := e.openReader(ctx, route, sub.Request)
	if err != nil {
		return queryengine.EvalSnapshot{}, watchReadError(ctx, err)
	}
	defer func() { _ = reader.Close() }()
	snap, err := e.evaluate(ctx, reader, clock, sub)
	if err != nil {
		return queryengine.EvalSnapshot{}, watchReadError(ctx, err)
	}
	snap.VisibilityFingerprint = route.VisibilityFingerprint
	if !snap.Complete && sub.Analysis.Mode == sqlshape.ModeSatisfied {
		if err := e.readCompleteBranches(ctx, route, sub.Request, &snap); err != nil {
			return queryengine.EvalSnapshot{}, watchReadError(ctx, err)
		}
	}
	return snap, nil
}

// readCompleteBranches replaces the rows of an incomplete UNION with those of its
// complete branches, when these have any. Each branch is read on a connection of
// its own, because a connection says only whether all it has read is complete.
func (e *appWatchQueryEvaluator) readCompleteBranches(ctx context.Context, route queryengine.RouteContext, req sqlshape.AnalyzeRequest, snap *queryengine.EvalSnapshot) error {
	compound, ok := sqlshape.SplitCompound(req.SQL)
	if !ok {
		return nil
	}
	read := func(branches ...int) ([]queryengine.Row, bool, error) {
		reader, err := e.openReader(ctx, route, req)
		if err != nil {
			return nil, false, err
		}
		defer func() { _ = reader.Close() }()
		statement, params := compound.Only(snap.Columns, req.Params, branches...)
		prepared, _, err := prepareWatch(reader, statement)
		if err != nil {
			return nil, false, err
		}
		columns, rows, err := reader.query(prepared, watchArgs(params)...)
		if err != nil {
			return nil, false, err
		}
		return watchRows(columns, rows, occurrenceSource{}, reader.Untrusted(), !reader.CopyState().HasNonPersistable()), !reader.IncompleteEvidence(), nil
	}
	var complete []int
	for i := range compound.Branches() {
		_, whole, err := read(i)
		if err != nil {
			return err
		}
		if whole {
			complete = append(complete, i)
		}
	}
	if len(complete) == 0 {
		return nil
	}
	rows, whole, err := read(complete...)
	if err != nil {
		return err
	}
	if whole && len(rows) > 0 {
		snap.Rows, snap.CompleteBranches = rows, true
	}
	return nil
}

func (e *appWatchQueryEvaluator) evaluate(ctx context.Context, reader *watchReader, clock *questionrelations.Clock, sub *queryengine.Subscription) (queryengine.EvalSnapshot, error) {
	req := sub.Request
	if sub.Analysis.EvaluatedSQL != "" {
		req.SQL = sub.Analysis.EvaluatedSQL
	}
	req.ReAdmission = true
	prepared, facts, err := prepareWatch(reader, req.SQL)
	if err != nil {
		return queryengine.EvalSnapshot{}, err
	}
	if _, refusal := sqlshape.Analyze(req, e.catalog, facts); refusal != nil {
		if refusal.CatalogReason == sqlshape.NonWatchableWithheld {
			// A prepared statement passed the recipient's reach, so only the
			// relation's owner is missing.
			kind := queryengine.ErrAuthorityRevoked
			if prepared != nil {
				kind = queryengine.ErrAuthorityOutage
			}
			return queryengine.EvalSnapshot{}, fmt.Errorf("%w: %s withheld", kind, refusal.Relation)
		}
		return queryengine.EvalSnapshot{}, fmt.Errorf("executed statement refused: %w", refusal)
	}
	snap := queryengine.EvalSnapshot{AttachmentIDs: reader.attachments, WallClock: clock.Now.UTC()}
	if snap.Position, err = e.positions(ctx, sub.Route.SessionID, sub.Analysis.RevisionInputs); err != nil {
		return snap, err
	}
	var occurrence occurrenceSource
	if sub.Analysis.Mode == sqlshape.ModeOccurrence {
		if occurrence, err = e.occurrenceSource(sub.Analysis, sub.OccurrenceEpoch); err != nil {
			return snap, err
		}
		mark, err := reader.occurrenceWatermark(occurrence, clock.Now)
		if err != nil {
			return snap, err
		}
		snap.OccurrenceEpoch, snap.OldestRetainedSeq, snap.LatestOccurrenceSeq = mark.Epoch, mark.OldestRetainedSeq, mark.LatestSeq
	}
	if snap.ClockValues, err = reader.clockValues(sub.Analysis.ClockComparisons); err != nil {
		return snap, err
	}
	if sub.Analysis.Mode == sqlshape.ModeOccurrence {
		after, owed := sub.OccurrencesToRead(snap.OccurrenceEpoch)
		if prepared, err = reader.Prepare(occurrencePage(req.SQL, occurrence.sequence, after, owed)); err != nil {
			return snap, err
		}
	}
	args := watchArgs(req.Params)
	if occurrence.zone != nil {
		// Before registration has read a watermark there is nothing to catch up on.
		clock.Zone, clock.After, clock.Until = occurrence.zone.String(), clock.Now, clock.Now
		if sub.OccurrenceEpoch != "" {
			clock.After = questionrelations.MinuteDue(occurrence.zone, sub.ExaminedThrough)
		}
	}
	columns, rows, err := reader.query(prepared, args...)
	if err != nil {
		return snap, err
	}
	snap.Columns = columns
	snap.HasMorePages = sub.Analysis.Mode == sqlshape.ModeOccurrence && len(rows) == queryengine.OccurrencePageSize
	snap.Rows = watchRows(columns, rows, occurrence, reader.Untrusted(), !reader.CopyState().HasNonPersistable())
	if occurrence.zone != nil {
		if err := nextGenerated(reader, clock, prepared, args, occurrence, sub.ExpiresAt, &snap); err != nil {
			return snap, err
		}
	}
	snap.OnlyLaterRows = sub.Analysis.Mode == sqlshape.ModeOccurrence &&
		!slices.ContainsFunc(snap.Rows, func(r queryengine.Row) bool { return r.OccurrenceEpoch != snap.OccurrenceEpoch })
	if snap.Complete = !reader.IncompleteEvidence(); !snap.Complete {
		snap.IncompleteReason = "incomplete_evidence"
	}
	return snap, nil
}

// nextGenerated dates the generated rows and finds when the statement has its
// next one, by running it over the time ahead.
func nextGenerated(reader *watchReader, clock *questionrelations.Clock, prepared *shell.Prepared, args []any, source occurrenceSource, expires time.Time, snap *queryengine.EvalSnapshot) error {
	for i := range snap.Rows {
		due := questionrelations.MinuteDue(source.zone, snap.Rows[i].OccurrenceSeq)
		snap.Rows[i].DueInstant = &due
	}
	snap.GeneratedUntil = clock.Now.AddDate(0, 0, queryengine.MaxGeneratedDays)
	if !expires.IsZero() && expires.Before(snap.GeneratedUntil) {
		snap.GeneratedUntil = expires
	}
	clock.After, clock.Until = clock.Now, snap.GeneratedUntil
	columns, rows, err := reader.query(prepared, args...)
	if err != nil {
		return err
	}
	for _, row := range watchRows(columns, rows, source, false, false) {
		if due := questionrelations.MinuteDue(source.zone, row.OccurrenceSeq); snap.NextGenerated.IsZero() || due.Before(snap.NextGenerated) {
			snap.NextGenerated = due
		}
	}
	return nil
}

func watchArgs(params []sqlshape.ParamValue) []any {
	args := make([]any, len(params))
	for i, param := range params {
		args[i] = param.Any()
	}
	return args
}

// occurrencePage limits an occurrence statement to its owed rows and the next
// ones after a sequence number, in order.
func occurrencePage(statement, sequence string, after int64, owed []int64) string {
	column := quoteSQLIdent(sequence)
	wanted := fmt.Sprintf("%s > %d", column, after)
	if len(owed) > 0 {
		numbers := make([]string, len(owed))
		for i, seq := range owed {
			numbers[i] = strconv.FormatInt(seq, 10)
		}
		wanted += " OR " + column + " IN (" + strings.Join(numbers, ", ") + ")"
	}
	statement = strings.TrimRight(statement, "; \t\r\n")
	return fmt.Sprintf("SELECT * FROM (\n%s\n) WHERE %s ORDER BY %s LIMIT %d", statement, wanted, column, queryengine.OccurrencePageSize)
}

// watchRows types result rows. Provenance and persistence are facts of the
// whole statement, because SQL does not say which input a value came from.
func watchRows(columns []string, rows [][]any, occurrence occurrenceSource, untrusted, persistable bool) []queryengine.Row {
	sequence, epoch := -1, -1
	for i, column := range columns {
		if sequence < 0 && occurrence.sequence != "" && strings.EqualFold(column, occurrence.sequence) {
			sequence = i
		}
		if epoch < 0 && occurrence.epoch != "" && strings.EqualFold(column, occurrence.epoch) {
			epoch = i
		}
	}
	var out []queryengine.Row
	for _, values := range rows {
		row := queryengine.Row{Values: make([]sqlshape.ParamValue, len(values)), Untrusted: untrusted, Persistable: persistable}
		for i, value := range values {
			row.Values[i] = anyToParamValue(value)
		}
		if sequence >= 0 {
			row.OccurrenceSeq, _ = values[sequence].(int64)
		}
		if epoch >= 0 {
			row.OccurrenceEpoch, _ = values[epoch].(string)
		}
		out = append(out, row)
	}
	return out
}

// ValidateBasis reports whether a snapshot still describes the recipient's
// current authority, databases and source revisions. Record readers do not
// share one host snapshot, so an advance during the read rejects it unless it can
// only have added later rows.
func (e *appWatchQueryEvaluator) ValidateBasis(ctx context.Context, route queryengine.RouteContext, snap queryengine.EvalSnapshot) (bool, error) {
	if snap.VisibilityFingerprint == "" || snap.VisibilityFingerprint != route.VisibilityFingerprint {
		return false, nil
	}
	live, err := e.liveResolve(ctx, &queryengine.Subscription{Route: route})
	if err != nil {
		return false, err
	}
	if live.VisibilityFingerprint != snap.VisibilityFingerprint {
		return false, nil
	}
	source, err := e.open(ctx, route)
	if err != nil {
		return false, err
	}
	for operand, opened := range snap.AttachmentIDs {
		_, current, err := source.lease(ctx, operand)
		if errors.Is(err, shell.ErrUnknownName) || err == nil && current != opened {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	if snap.OnlyLaterRows {
		return true, nil
	}
	for key, read := range snap.Position.Entries {
		current := e.observedRevision(key.Store, route.SessionID)
		if key.Database == queryengine.HostStoreDatabase {
			if current, err = e.hostRevision(ctx, key.Table); err != nil {
				return false, err
			}
		}
		if current != read {
			return false, nil
		}
	}
	return true, nil
}

// idKinds looks up the kind of every question row that a statement names by ID.
func (r *watchReader) idKinds(bound map[string][]sqlshape.ParamValue) (map[string]string, error) {
	kinds := map[string]string{}
	for relation, ids := range bound {
		prepared, err := r.Prepare("SELECT kind FROM " + quoteRelation(relation) + " WHERE id = ? LIMIT 1")
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			_, rows, err := r.query(prepared, id.Any())
			if err != nil {
				return nil, err
			}
			if len(rows) == 1 {
				kinds[sqlshape.IDKey(relation, id)], _ = rows[0][0].(string)
			} else if r.IncompleteEvidence() {
				return nil, fmt.Errorf("%w: %s is incomplete", queryengine.ErrAuthorityOutage, relation)
			}
		}
	}
	return kinds, nil
}

// clockValues reads every value of the clock columns that a statement compares.
func (r *watchReader) clockValues(comparisons []sqlshape.ClockComparison) ([]queryengine.ClockValue, error) {
	var out []queryengine.ClockValue
	seen := map[[2]string]bool{}
	for _, compared := range comparisons {
		if key := [2]string{compared.Relation, compared.Column}; !seen[key] {
			seen[key] = true
			column := quoteSQLIdent(compared.Column)
			prepared, err := r.Prepare("SELECT DISTINCT " + column + " FROM " + quoteRelation(compared.Relation) + " WHERE " + column + " IS NOT NULL")
			if err != nil {
				return nil, err
			}
			_, rows, err := r.query(prepared)
			if err != nil {
				return nil, err
			}
			for _, row := range rows {
				if ms, ok := row[0].(int64); ok {
					out = append(out, queryengine.ClockValue{Relation: compared.Relation, Column: compared.Column, Ms: ms})
				}
			}
		}
	}
	return out, nil
}

func quoteRelation(key string) string {
	schema, name := splitQualifiedRel(key)
	return quoteSQLIdent(schema) + "." + quoteSQLIdent(name)
}

func splitQualifiedRel(key string) (schema, rel string) {
	if s, r, ok := strings.Cut(key, "."); ok {
		return s, r
	}
	return "main", key
}

func anyToParamValue(v any) sqlshape.ParamValue {
	switch x := v.(type) {
	case nil:
		return sqlshape.NullParam()
	case int64:
		return sqlshape.IntParam(x)
	case int:
		return sqlshape.IntParam(int64(x))
	case float64:
		return sqlshape.RealParam(x)
	case string:
		return sqlshape.TextParam(x)
	case []byte:
		return sqlshape.BlobParam(x)
	default:
		return sqlshape.TextParam(fmt.Sprint(x))
	}
}
