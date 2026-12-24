package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pathnotice"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

type appWatchEvaluatorConfig struct {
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
			return facts, nil
		}
	}
	err = reader.failure(ctx, err)
	if evalErr := (*queryengine.EvalError)(nil); errors.As(err, &evalErr) {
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
		return nil, sqlshape.AuthorizerFacts{Compiled: true, Withheld: []string{string(denied.Relation)}}, nil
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
	facts := sqlshape.AuthorizerFacts{Compiled: true, Schemas: plan.Schemas, TempObjects: plan.TempObjects, Functions: plan.Functions, Withheld: plan.Unserved, Roots: reader.roots}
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

// positions reads the revision of every input. tx is the registration
// transaction, or nil to read the host store directly. reader holds the
// databases whose saved tables the inputs name; it may be nil without any.
func (e *appWatchQueryEvaluator) positions(ctx context.Context, tx *sql.Tx, reader *watchReader, route queryengine.RouteContext, inputs []sqlshape.RevisionInput) (queryengine.PositionVector, error) {
	pos := queryengine.NewPositionVector()
	for _, input := range inputs {
		key := storeKeyOf(input)
		switch {
		case input.Contract == sqlshape.ContractClock:
		case input.Contract == sqlshape.ContractObserved:
			pos.Entries[key] = e.observedRevision(observedPart(key, route))
		case input.Database == queryengine.HostStoreDatabase:
			revision, err := e.hostRevision(ctx, tx, input.Table)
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

func (e *appWatchQueryEvaluator) hostRevision(ctx context.Context, tx *sql.Tx, table string) (int64, error) {
	const query = `SELECT revision FROM watch_table_revisions WHERE table_name = ?1`
	var row *sql.Row
	if tx != nil {
		row = tx.QueryRowContext(ctx, query, table)
	} else {
		row = e.hostDB.QueryRowContext(ctx, query, table)
	}
	var revision int64
	if err := row.Scan(&revision); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("read revision of %s: %w", table, err)
	}
	return revision, nil
}

// occurrenceSource names the relation and columns that order an occurrence
// statement's rows.
type occurrenceSource struct{ relation, sequence, epoch string }

func (e *appWatchQueryEvaluator) occurrenceSource(analysis *sqlshape.Analysis) (occurrenceSource, error) {
	if len(analysis.ReadRelations) == 0 {
		return occurrenceSource{}, errors.New("occurrence statement reads no relation")
	}
	schema, name := splitQualifiedRel(analysis.ReadRelations[0])
	spec, ok := e.catalog.LookupRelation(schema, name)
	if !ok || spec.OccurrenceKey == "" {
		return occurrenceSource{}, fmt.Errorf("occurrence metadata unavailable for %s.%s", schema, name)
	}
	return occurrenceSource{relation: quoteSQLIdent(schema) + "." + quoteSQLIdent(name), sequence: spec.OccurrenceKey, epoch: spec.EpochColumn}, nil
}

// occurrenceWatermark reads an occurrence relation's bounds through the same
// managed reader as its rows.
func (r *watchReader) occurrenceWatermark(source occurrenceSource) (queryengine.OccurrenceWatermark, error) {
	var mark queryengine.OccurrenceWatermark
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
		if mark.source, err = e.occurrenceSource(analysis); err != nil {
			return nil, err
		}
	}
	if mark.reader, err = e.openReader(ctx, route, req); err != nil {
		return nil, watchReadError(ctx, err)
	}
	return mark, nil
}

func (m *watchWatermark) Read(ctx context.Context, tx *sql.Tx) (queryengine.PositionVector, queryengine.OccurrenceWatermark, error) {
	pos, err := m.evaluator.positions(ctx, tx, m.reader, m.route, m.analysis.RevisionInputs)
	if err != nil || m.source.relation == "" {
		return pos, queryengine.OccurrenceWatermark{}, err
	}
	mark, err := m.reader.occurrenceWatermark(m.source)
	if err != nil {
		return pos, queryengine.OccurrenceWatermark{}, fmt.Errorf("read occurrence watermark of %s: %w", m.source.relation, m.reader.failure(ctx, err))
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
func (e *appWatchQueryEvaluator) Evaluate(ctx context.Context, route queryengine.RouteContext, sub *queryengine.Subscription) (_ queryengine.EvalSnapshot, err error) {
	if sub == nil || sub.Analysis == nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: "missing subscription analysis"}
	}
	ctx, ended := e.followed.begin(ctx, sub)
	defer func() { ended(err) }()
	reader, err := e.openReader(ctx, route, sub.Request)
	if err != nil {
		return queryengine.EvalSnapshot{}, watchReadError(ctx, err)
	}
	defer func() { _ = reader.Close() }()
	snap, err := e.evaluate(ctx, reader, sub)
	if err = reader.failure(ctx, err); err != nil {
		return queryengine.EvalSnapshot{}, err
	}
	snap.VisibilityFingerprint = route.VisibilityFingerprint
	return snap, nil
}

func (e *appWatchQueryEvaluator) evaluate(ctx context.Context, reader *watchReader, sub *queryengine.Subscription) (queryengine.EvalSnapshot, error) {
	req := sub.Request
	if sub.Analysis.EvaluatedSQL != "" {
		req.SQL = sub.Analysis.EvaluatedSQL
	}
	req.ReAdmission = true
	snap := queryengine.EvalSnapshot{AttachmentIDs: reader.attachments, WallClock: time.Now().UTC()}
	var err error
	if snap.Position, err = e.positions(ctx, nil, reader, sub.Route, sub.Analysis.RevisionInputs); err != nil {
		return snap, err
	}
	for key, generation := range snap.Position.Entries {
		if key.Root != "" && reader.roots[key.Database] != key.Root {
			return snap, &queryengine.EvalError{Code: queryengine.EvalErrRelationRemoved, Message: key.Database + " belongs to another folder"}
		}
		if key.Store == sqlshape.UserDataStore && generation < sub.Position.Entries[key] {
			// Commits are only ever added, so this is another database.
			return snap, &queryengine.EvalError{Code: queryengine.EvalErrRelationRemoved, Message: key.Database + " was replaced"}
		}
	}
	prepared, facts, err := prepareWatch(reader, req)
	switch {
	case err != nil:
		return queryengine.EvalSnapshot{}, err
	case len(facts.Removed) > 0:
		return snap, &queryengine.EvalError{Code: queryengine.EvalErrRelationRemoved, Message: facts.Removed[0] + " was removed"}
	case len(facts.Redefined) > 0:
		return snap, &queryengine.EvalError{Code: queryengine.EvalErrDefinitionChanged, Message: facts.Redefined[0] + " was redefined"}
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
	var occurrence occurrenceSource
	if sub.Analysis.Mode == sqlshape.ModeOccurrence {
		if occurrence, err = e.occurrenceSource(sub.Analysis); err != nil {
			return snap, err
		}
		mark, err := reader.occurrenceWatermark(occurrence)
		if err != nil {
			return snap, err
		}
		snap.OccurrenceEpoch, snap.OldestRetainedSeq, snap.LatestOccurrenceSeq = mark.Epoch, mark.OldestRetainedSeq, mark.LatestSeq
	}
	args := make([]any, len(req.Params))
	for i, param := range req.Params {
		args[i] = param.Any()
	}
	columns, rows, err := reader.query(prepared, args...)
	if err != nil {
		return snap, err
	}
	snap.Columns = columns
	snap.Rows = watchRows(columns, rows, occurrence, reader.Untrusted(), !reader.CopyState().HasNonPersistable())
	if snap.Complete = !reader.IncompleteEvidence(); !snap.Complete {
		snap.IncompleteReason = "incomplete_evidence"
	}
	return snap, nil
}

// watchRows types result rows. Provenance and persistence are facts of the
// whole statement, because SQL does not say which input a value came from.
func watchRows(columns []string, rows [][]any, occurrence occurrenceSource, untrusted, persistable bool) []queryengine.Row {
	sequence, epoch := -1, -1
	for i, column := range columns {
		if occurrence.sequence != "" && strings.EqualFold(column, occurrence.sequence) {
			sequence = i
		}
		if occurrence.epoch != "" && strings.EqualFold(column, occurrence.epoch) {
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
// share one host snapshot, so an advance during the read rejects it.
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
	for key, read := range snap.Position.Entries {
		if key.Store == sqlshape.UserDataStore {
			// Nothing committed there while the read held it, and a commit
			// since then has woken the watch again.
			continue
		}
		current := e.observedRevision(observedPart(key, route))
		if key.Database == queryengine.HostStoreDatabase {
			if current, err = e.hostRevision(ctx, nil, key.Table); err != nil {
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
			_, rows, err := reader.query(prepared, id.Any())
			if err != nil {
				return nil, err
			}
			if len(rows) > 0 || !reader.IncompleteEvidence() {
				known[relation+":"+sqlshape.FormatSQLLiteral(id)] = len(rows) > 0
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
