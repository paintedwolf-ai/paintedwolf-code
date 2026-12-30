package app

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/hostzone"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/watch"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pathnotice"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

type appWatchEvaluatorConfig struct {
	clock       watch.Clock
	hostDB      *db.Store
	catalog     sqlshape.CatalogView
	open        func(ctx context.Context, route queryengine.RouteContext) (*watchSource, error)
	liveResolve func(ctx context.Context, sub *queryengine.Subscription) (queryengine.RouteContext, error)
}

// appWatchQueryEvaluator authorizes and evaluates watch statements through the
// recipient's ordinary managed read path, and holds the revisions of stores
// that live in memory.
type appWatchQueryEvaluator struct {
	appWatchEvaluatorConfig
	followed followedPaths

	obsMu        sync.Mutex
	obsRevisions map[observedStore]int64
	obsWake      func(observedStore)
}

var _ queryengine.SourceEvaluator = (*appWatchQueryEvaluator)(nil)

func newAppWatchQueryEvaluator(cfg appWatchEvaluatorConfig) *appWatchQueryEvaluator {
	return &appWatchQueryEvaluator{
		appWatchEvaluatorConfig: cfg,
		obsRevisions:            map[observedStore]int64{},
		followed:                followedPaths{changed: func([]observedStore) {}, sets: map[string]*pathnotice.Set{}},
	}
}

// OnObserved sets the callback for an observed store that advanced.
func (e *appWatchQueryEvaluator) OnObserved(fn func(observedStore)) {
	e.obsMu.Lock()
	e.obsWake = fn
	e.obsMu.Unlock()
}

// ObservedStoreAdvanced raises an in-memory store, or a part of it, to a
// revision.
func (e *appWatchQueryEvaluator) ObservedStoreAdvanced(part observedStore, revision int64) {
	e.obsMu.Lock()
	advanced := revision > e.obsRevisions[part]
	if advanced {
		e.obsRevisions[part] = revision
	}
	wake := e.obsWake
	e.obsMu.Unlock()
	if advanced && wake != nil {
		wake(part)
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

// Authorize compiles the statement on the recipient's managed connection.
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
		if _, facts, err = prepareWatch(reader, req); err == nil {
			if analysis, refusal := sqlshape.Analyze(req, e.catalog, facts); refusal == nil && len(analysis.BoundIDs) != 0 {
				facts.IDKinds, err = reader.idKinds(analysis.BoundIDs)
			}
			return facts, err
		}
	}
	err = reader.failure(ctx, err)
	if evalErr := (*queryengine.EvalError)(nil); errors.As(err, &evalErr) && evalErr.Code == queryengine.EvalErrSQLError {
		return sqlshape.AuthorizerFacts{CompileError: evalErr.Message}, nil
	}
	return sqlshape.AuthorizerFacts{}, err
}

// prepareWatch compiles a statement and reports its read set. A relation the
// recipient may not read, or that no owner serves here, is withheld.
func prepareWatch(reader *watchReader, req sqlshape.AnalyzeRequest) (*shell.Prepared, sqlshape.AuthorizerFacts, error) {
	lost, err := reader.lostDefinitions(req.Saved)
	if err != nil || len(lost.Removed)+len(lost.Redefined) > 0 {
		return nil, lost, err
	}
	prepared, err := reader.Prepare(req.SQL)
	if denied, ok := shell.RecordsDenied(err); ok {
		return nil, sqlshape.AuthorizerFacts{Compiled: true, Stopped: true, Withheld: []string{string(denied.Relation)}}, nil
	}
	if function, ok := shell.FunctionRefused(err); ok {
		return nil, sqlshape.AuthorizerFacts{Compiled: true, Stopped: true, Functions: []string{function}, CompileError: err.Error()}, nil
	}
	if err != nil {
		return nil, sqlshape.AuthorizerFacts{}, err
	}
	plan, err := prepared.Facts()
	if err != nil {
		return nil, sqlshape.AuthorizerFacts{}, err
	}
	if plan.Writes || plan.DDL {
		return nil, sqlshape.AuthorizerFacts{CompileError: "watch statements only read"}, nil
	}
	facts := sqlshape.AuthorizerFacts{Compiled: true, Schemas: plan.Schemas, TempObjects: plan.TempObjects, Functions: plan.Functions, Unserved: plan.Unserved, Roots: reader.roots}
	for _, read := range plan.Reads {
		facts.Reads = append(facts.Reads, sqlshape.AuthorizerRead(read))
	}
	for _, object := range plan.Saved {
		facts.Saved = append(facts.Saved, sqlshape.SavedObject{
			Schema: object.Schema, Name: object.Name, Database: reader.names[object.Schema],
			View: object.View, Digest: object.Digest, Keys: object.Keys,
		})
	}
	return prepared, facts, nil
}

// lostDefinitions compares the saved objects a statement was admitted with to
// the ones its databases hold now.
func (r *watchReader) lostDefinitions(admitted []sqlshape.SavedObject) (sqlshape.AuthorizerFacts, error) {
	facts := sqlshape.AuthorizerFacts{Compiled: true}
	for _, object := range admitted {
		current, found, err := r.SavedObject(object.Schema, object.Name)
		switch {
		case err != nil:
			return sqlshape.AuthorizerFacts{}, err
		case !found:
			facts.Removed = append(facts.Removed, object.Name)
		case current.View != object.View || current.Digest != object.Digest:
			facts.Redefined = append(facts.Redefined, object.Name)
		}
	}
	return facts, nil
}

// watchAnswer is what one statement returned, and what it could not read.
type watchAnswer struct {
	columns []string
	rows    [][]any
	gaps    []queryengine.Gap
}

// query runs one statement to its end.
func (r *watchReader) query(prepared *shell.Prepared, args ...any) (watchAnswer, error) {
	cursor, err := prepared.Execute(shell.Parameters{Positional: args})
	if err != nil {
		return watchAnswer{}, err
	}
	defer func() { _ = cursor.Close() }()
	var out watchAnswer
	for {
		row, err := cursor.Next()
		if err != nil {
			return watchAnswer{}, err
		}
		if row == nil {
			out.columns = cursor.Columns
			for _, entry := range cursor.Coverage() {
				if gap := (queryengine.Gap{Relation: entry.Relation, Reason: entry.Reason}); !slices.Contains(out.gaps, gap) {
					out.gaps = append(out.gaps, gap)
				}
			}
			return out, nil
		}
		if len(out.rows) == queryengine.MaxEvaluationRows {
			return watchAnswer{}, &queryengine.EvalError{Code: queryengine.EvalErrBudget, Limit: "rows", Message: "evaluation exceeded maximum row budget"}
		}
		out.rows = append(out.rows, row)
	}
}

// positions reads the revision of every input. tx is the registration
// transaction, or nil to read the host store directly. reader holds the
// databases whose saved tables the inputs name; it may be nil without any.
func (e *appWatchQueryEvaluator) positions(ctx context.Context, reader *watchReader, route queryengine.RouteContext, inputs []sqlshape.RevisionInput) (queryengine.PositionVector, error) {
	pos := queryengine.NewPositionVector()
	for _, input := range inputs {
		key := storeKeyOf(input)
		switch {
		case input.Contract == sqlshape.ContractClock:
		case input.Contract == sqlshape.ContractObserved:
			pos.Entries[key] = e.observedRevision(observedPart(key, route))
		case input.Database == queryengine.HostStoreDatabase:
			revision, err := e.hostRevision(ctx, input.Table)
			if err != nil {
				return pos, err
			}
			pos.Entries[key] = revision
		case input.Store == sqlshape.UserDataStore:
			generation, ok := reader.generation(input.Database)
			if !ok {
				return pos, fmt.Errorf("%w: database %s is not open", queryengine.ErrAuthorityOutage, input.Database)
			}
			pos.Entries[key] = generation
		default:
			return pos, fmt.Errorf("no owner records revisions of %s in %s", input.Table, input.Database)
		}
	}
	return pos, nil
}

// observedPart is the part of an in-memory store that a recipient reads.
func observedPart(key queryengine.StoreKey, route queryengine.RouteContext) observedStore {
	return observedStore{store: key.Store, project: route.ProjectID, root: key.Root, session: route.SessionID}
}

// observedRevision grows whenever a part of the store that this reader sees
// advances.
func (e *appWatchQueryEvaluator) observedRevision(reader observedStore) int64 {
	e.obsMu.Lock()
	defer e.obsMu.Unlock()
	var revision int64
	for part, advanced := range e.obsRevisions {
		if part.reaches(reader) {
			revision += advanced
		}
	}
	return revision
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
	schema          string
	name            recordrelations.Name
	sequence, epoch string
	zone            *time.Location
	open            *sqlshape.SinceOpenSpec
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
	source := occurrenceSource{schema: strings.ToLower(schema), name: recordrelations.Name(spec.Name), sequence: spec.OccurrenceKey, epoch: spec.EpochColumn, open: spec.SinceOpen}
	if spec.Generated {
		loc, err := time.LoadLocation(hostzone.Resolve(cmp.Or(analysis.GeneratedZone, epoch)))
		if err != nil {
			return occurrenceSource{}, err
		}
		source.zone = loc
	}
	return source, nil
}

// occurrenceWatermark reads how far an occurrence relation reaches. A bound that
// cannot be read is not known, which is neither an empty relation nor a loss.
func (r *watchReader) occurrenceWatermark(source occurrenceSource, now time.Time) (queryengine.OccurrenceWatermark, error) {
	if source.zone != nil {
		return queryengine.OccurrenceWatermark{Epoch: source.zone.String(), LatestSeq: questionrelations.LastDueMinute(source.zone, now)}, nil
	}
	bounds, err := r.Bounds(source.schema, source.name)
	if err != nil {
		return queryengine.OccurrenceWatermark{}, fmt.Errorf("%w: how far %s reaches is not known: %w", queryengine.ErrAuthorityOutage, source.name, err)
	}
	return queryengine.OccurrenceWatermark{Epoch: bounds.Epoch, LatestSeq: bounds.Latest, OldestRetainedSeq: bounds.Oldest}, nil
}

// watchWatermark is an opened registration watermark. Only an occurrence
// statement and saved tables need its managed reader.
type watchWatermark struct {
	evaluator *appWatchQueryEvaluator
	route     queryengine.RouteContext
	analysis  *sqlshape.Analysis
	reader    *watchReader
	source    occurrenceSource
}

// OpenWatermark opens the managed connection an occurrence watermark reads.
func (e *appWatchQueryEvaluator) OpenWatermark(ctx context.Context, route queryengine.RouteContext, req sqlshape.AnalyzeRequest, analysis *sqlshape.Analysis) (queryengine.WatermarkSource, error) {
	mark := &watchWatermark{evaluator: e, route: route, analysis: analysis}
	saved := slices.ContainsFunc(analysis.RevisionInputs, func(input sqlshape.RevisionInput) bool { return input.Store == sqlshape.UserDataStore })
	if analysis.Mode != sqlshape.ModeOccurrence && !saved {
		return mark, nil
	}
	var err error
	if analysis.Mode == sqlshape.ModeOccurrence {
		if mark.source, err = e.occurrenceSource(analysis, ""); err != nil {
			return nil, err
		}
	}
	if req.Since != sqlshape.SinceOpen {
		mark.source.open = nil
	}
	if mark.reader, err = e.openReader(ctx, route, req); err != nil {
		return nil, watchReadError(ctx, err)
	}
	return mark, nil
}

func (m *watchWatermark) Read(ctx context.Context) (queryengine.PositionVector, queryengine.OccurrenceWatermark, error) {
	pos, err := m.evaluator.positions(ctx, m.reader, m.route, m.analysis.RevisionInputs)
	if err != nil || m.source.name == "" {
		return pos, queryengine.OccurrenceWatermark{}, err
	}
	mark, err := m.reader.occurrenceWatermark(m.source, m.evaluator.clock.Now())
	if err == nil && m.source.open != nil {
		mark.OpenSeqs, err = m.reader.openOccurrences(m.source)
	}
	return pos, mark, err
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
func (e *appWatchQueryEvaluator) Evaluate(ctx context.Context, route queryengine.RouteContext, sub *queryengine.Subscription) (_ queryengine.EvalSnapshot, err error) {
	if sub == nil || sub.Analysis == nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: "missing subscription analysis"}
	}
	clock := &questionrelations.Clock{Now: e.clock.Now(), Since: sub.AnchorTime}
	ctx = questionrelations.WithClock(ctx, clock)
	ctx, ended := e.followed.begin(ctx, sub)
	defer func() { ended(err) }()
	source, err := e.open(ctx, route)
	if err != nil {
		return queryengine.EvalSnapshot{}, watchReadError(ctx, err)
	}
	// Records of the host store alone are read from one state of it, so writes
	// that go on meanwhile cannot spoil the look.
	oneState := !slices.ContainsFunc(sub.Analysis.RevisionInputs, func(input sqlshape.RevisionInput) bool {
		return input.Contract == sqlshape.ContractObserved
	})
	if oneState {
		state, scope := db.WithReadScope(ctx)
		defer scope.Close()
		ctx = state
	}
	reader, err := source.read(ctx, sub.Request.Database, sub.Request.Attached)
	if err != nil {
		return queryengine.EvalSnapshot{}, watchReadError(ctx, err)
	}
	defer func() { _ = reader.Close() }()
	snap, err := e.evaluate(ctx, reader, clock, sub)
	if err = reader.failure(ctx, err); err != nil {
		return queryengine.EvalSnapshot{}, err
	}
	snap.VisibilityFingerprint = route.VisibilityFingerprint
	snap.Stands = snap.Stands || oneState
	if !snap.Complete && !snap.RowsHold && sub.Analysis.Mode == sqlshape.ModeSatisfied {
		if err := readCompleteBranches(ctx, source, sub.Request, &snap); err != nil {
			return queryengine.EvalSnapshot{}, watchReadError(ctx, err)
		}
	}
	return snap, nil
}

// readCompleteBranches replaces the rows of an incomplete UNION with those of its
// complete branches, when these have any. Each branch is read on a connection of
// its own, because a connection says only whether all it has read is complete.
func readCompleteBranches(ctx context.Context, source *watchSource, req sqlshape.AnalyzeRequest, snap *queryengine.EvalSnapshot) error {
	compound, ok := sqlshape.SplitCompound(req.SQL)
	if !ok {
		return nil
	}
	read := func(branches ...int) ([]queryengine.Row, bool, error) {
		reader, err := source.read(ctx, req.Database, req.Attached)
		if err != nil {
			return nil, false, err
		}
		defer func() { _ = reader.Close() }()
		statement, params := compound.Only(snap.Columns, req.Params, branches...)
		prepared, _, err := prepareWatch(reader, sqlshape.AnalyzeRequest{SQL: statement})
		if err != nil {
			return nil, false, err
		}
		answer, err := reader.query(prepared, watchArgs(params)...)
		if err != nil {
			return nil, false, err
		}
		return watchRows(answer.columns, answer.rows, occurrenceSource{}, reader.Untrusted(), !reader.CopyState().HasNonPersistable()), !reader.IncompleteEvidence(), nil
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
		snap.Rows, snap.RowsHold = rows, true
	}
	return nil
}

func (e *appWatchQueryEvaluator) evaluate(ctx context.Context, reader *watchReader, clock *questionrelations.Clock, sub *queryengine.Subscription) (queryengine.EvalSnapshot, error) {
	req := sub.Request
	if sub.Analysis.EvaluatedSQL != "" {
		req.SQL = sub.Analysis.EvaluatedSQL
	}
	req.ReAdmission = true
	prepared, facts, err := prepareWatch(reader, req)
	if err != nil {
		err = reader.failure(ctx, err)
		var failed *queryengine.EvalError
		if !errors.As(err, &failed) || failed.Code != queryengine.EvalErrSQLError {
			return queryengine.EvalSnapshot{}, err
		}
		facts.CompileError = failed.Message
	}
	if _, err := queryengine.AnalyzeStored(req, e.catalog, facts); err != nil {
		return queryengine.EvalSnapshot{}, err
	}
	snap := queryengine.EvalSnapshot{AttachmentIDs: reader.attachments, WallClock: clock.Now.UTC()}
	if snap.Position, err = e.positions(ctx, reader, sub.Route, sub.Analysis.RevisionInputs); err != nil {
		return snap, err
	}
	for key, generation := range snap.Position.Entries {
		if key.Root != "" && reader.roots[key.Database] != key.Root || key.Store == sqlshape.UserDataStore && generation < sub.Position.Entries[key] {
			return snap, queryengine.RemovedRelation(key.Database)
		}
	}
	var occurrence occurrenceSource
	if sub.Analysis.Mode == sqlshape.ModeOccurrence {
		if occurrence, err = e.occurrenceSource(sub.Analysis, sub.Occurrences.Epoch); err != nil {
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
	args := watchArgs(req.Params)
	if sub.Analysis.Mode == sqlshape.ModeOccurrence {
		after, owed := sub.OccurrencesToRead(snap.OccurrenceEpoch)
		if occurrence.zone != nil {
			clock.Zone, clock.After, clock.Until = occurrence.zone.String(), clock.Now, clock.Now
			if after != 0 {
				clock.After = questionrelations.MinuteDue(occurrence.zone, after)
			}
		}
		owedJSON, err := json.Marshal(owed)
		if err != nil {
			return snap, err
		}
		if prepared, err = reader.Prepare(occurrencePage(req.SQL, occurrence.sequence)); err != nil {
			return snap, err
		}
		args = append(args, slices.Min(append(owed, after+1)), after, string(owedJSON), int64(queryengine.OccurrencePageSize))
	}
	answer, err := reader.query(prepared, args...)
	if err != nil {
		return snap, err
	}
	snap.Columns = answer.columns
	snap.HasMorePages = sub.Analysis.Mode == sqlshape.ModeOccurrence && len(answer.rows) == queryengine.OccurrencePageSize
	snap.Rows = watchRows(answer.columns, answer.rows, occurrence, reader.Untrusted(), !reader.CopyState().HasNonPersistable())
	if occurrence.zone != nil {
		if err := nextGenerated(reader, clock, prepared, args, occurrence, sub.ExpiresAt, &snap); err != nil {
			return snap, err
		}
	}
	// A write only adds later rows to the occurrences of one epoch.
	snap.Stands = sub.Analysis.Mode == sqlshape.ModeOccurrence &&
		!slices.ContainsFunc(snap.Rows, func(r queryengine.Row) bool { return r.OccurrenceEpoch != snap.OccurrenceEpoch })
	snap.Complete, snap.Gaps, snap.RowsHold = !reader.IncompleteEvidence(), answer.gaps, sub.Analysis.RowsHold
	return snap, nil
}

func watchArgs(params []sqlshape.ParamValue) []any {
	args := make([]any, len(params))
	for i, param := range params {
		args[i] = param.Any()
	}
	return args
}

// occurrencePage limits an occurrence statement to its owed rows and the next
// ones after a sequence number, in order. The least of these, from which the
// relation is read, the number, the owed ones as JSON and the size of a page bind
// after the statement's own parameters.
func occurrencePage(statement, sequence string) string {
	column := quoteSQLIdent(sequence)
	return "SELECT * FROM (\n" + strings.TrimRight(statement, "; \t\r\n") + "\n) WHERE " + column +
		" >= ? AND (" + column + " > ? OR " + column + " IN (SELECT value FROM json_each(?))) ORDER BY " + column + " LIMIT ?"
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
// current authority and databases, and whether what it read belongs together. An
// advance during the read rejects a snapshot that does not stand by itself.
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
	if snap.Stands {
		return true, nil
	}
	for key, read := range snap.Position.Entries {
		if key.Store == sqlshape.UserDataStore {
			// Nothing committed there while the read held it, and a commit
			// since then has woken the watch again.
			continue
		}
		current := e.observedRevision(observedPart(key, route))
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

// CheckKnownKeys reports which bound IDs name a row now. An incomplete read
// leaves an ID it did not find unknown.
func (e *appWatchQueryEvaluator) CheckKnownKeys(ctx context.Context, route queryengine.RouteContext, req sqlshape.AnalyzeRequest, analysis *sqlshape.Analysis) (map[string]bool, error) {
	if analysis == nil || len(analysis.BoundIDs) == 0 {
		return nil, nil
	}
	reader, err := e.openReader(ctx, route, req)
	if err != nil {
		return nil, watchReadError(ctx, err)
	}
	defer func() { _ = reader.Close() }()
	known := map[string]bool{}
	for relation, ids := range analysis.BoundIDs {
		schema, name := splitQualifiedRel(relation)
		prepared, err := reader.Prepare("SELECT 1 FROM " + quoteSQLIdent(schema) + "." + quoteSQLIdent(name) + " WHERE id = ? LIMIT 1")
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			answer, err := reader.query(prepared, id.Any())
			if err != nil {
				return nil, err
			}
			if len(answer.rows) > 0 || !reader.IncompleteEvidence() {
				known[sqlshape.IDKey(relation, id)] = len(answer.rows) > 0
			}
		}
	}
	return known, nil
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

func (r *watchReader) openOccurrences(source occurrenceSource) ([]int64, error) {
	open := source.open
	prepared, err := r.Prepare("SELECT " + quoteSQLIdent(source.sequence) + " FROM " + quoteSQLIdent(source.schema) + "." + quoteSQLIdent(string(source.name)) +
		" WHERE kind = ? AND " + quoteSQLIdent(open.StateKey) + " IN (SELECT id FROM " + quoteSQLIdent(open.StateRelation) + " WHERE state = ?)")
	if err != nil {
		return nil, err
	}
	answer, err := r.query(prepared, open.EventKind, open.OpenState)
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, row := range answer.rows {
		if sequence, ok := row[0].(int64); ok {
			out = append(out, sequence)
		}
	}
	return out, nil
}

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
	answer, err := reader.query(prepared, args...)
	if err != nil {
		return err
	}
	for _, row := range watchRows(answer.columns, answer.rows, source, false, false) {
		if due := questionrelations.MinuteDue(source.zone, row.OccurrenceSeq); snap.NextGenerated.IsZero() || due.Before(snap.NextGenerated) {
			snap.NextGenerated = due
		}
	}
	return nil
}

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
			answer, err := r.query(prepared)
			if err != nil {
				return nil, err
			}
			for _, row := range answer.rows {
				if ms, ok := row[0].(int64); ok {
					out = append(out, queryengine.ClockValue{Relation: compared.Relation, Column: compared.Column, Ms: ms})
				}
			}
		}
	}
	return out, nil
}

func (r *watchReader) idKinds(bound map[string][]sqlshape.ParamValue) (map[string]string, error) {
	kinds := map[string]string{}
	for relation, ids := range bound {
		prepared, err := r.Prepare("SELECT kind FROM " + quoteRelation(relation) + " WHERE id = ? LIMIT 1")
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			answer, err := r.query(prepared, id.Any())
			if err != nil {
				return nil, err
			}
			if len(answer.rows) == 1 {
				kinds[sqlshape.IDKey(relation, id)], _ = answer.rows[0][0].(string)
			} else if r.IncompleteEvidence() {
				return nil, fmt.Errorf("%w: %s is incomplete", queryengine.ErrAuthorityOutage, relation)
			}
		}
	}
	return kinds, nil
}

func quoteRelation(key string) string {
	schema, name := splitQualifiedRel(key)
	return quoteSQLIdent(schema) + "." + quoteSQLIdent(name)
}
