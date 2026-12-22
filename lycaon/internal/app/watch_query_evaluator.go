package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"modernc.org/sqlite"
)

// WatchDatabaseBinding represents one authorized read-only database binding
// resolved through the managed binding owner (workspace.Frame or projected
// records reader), carrying its attachment identity, completeness/gaps, and
// cleanup handle.
type WatchDatabaseBinding struct {
	Operand          string
	AttachmentID     string
	DBPath           string
	Complete         bool
	IncompleteReason string
	Gaps             []string
	Withheld         []string
	// OpenReadOnly optionally supplies a pre-configured read-only SQLite DB
	// (e.g. with permission-projected records views mounted) instead of opening
	// DBPath directly.
	OpenReadOnly func(ctx context.Context) (*sql.DB, func() error, error)
}

// WatchDatabaseBinder resolves logical database operands ("$db/records.db",
// "$db/root-a.db", etc.) through the managed binding owner under live authority.
// Missing or unauthorized operands MUST fail closed.
type WatchDatabaseBinder func(ctx context.Context, route queryengine.RouteContext, operand string) (*WatchDatabaseBinding, error)

type appWatchEvaluatorConfig struct {
	hostDB      *db.Store
	catalog     sqlshape.CatalogView
	binder      WatchDatabaseBinder
	liveResolve func(ctx context.Context, sub *queryengine.Subscription) (queryengine.RouteContext, error)
}

// appWatchQueryEvaluator executes real read-only SQLite authorization and query
// evaluation through the managed binding owner, validates the exact executed
// statement (EvaluatedSQL) and attachment identities under live authority,
// tracks per-database revisions and occurrence watermarks under one snapshot,
// and manages observed-interest lifecycles.
type appWatchQueryEvaluator struct {
	hostDB      *db.Store
	catalog     sqlshape.CatalogView
	binder      WatchDatabaseBinder
	liveResolve func(ctx context.Context, sub *queryengine.Subscription) (queryengine.RouteContext, error)

	frameMu sync.RWMutex
	frames  map[string]*workspace.Frame // sessionID -> live workspace.Frame

	bindMu   sync.RWMutex
	bindings map[string]map[string]WatchDatabaseBinding // sessionID -> operand -> managed binding

	obsMu        sync.Mutex
	obsBySub     map[string][]queryengine.StoreKey
	obsRefCount  map[queryengine.StoreKey]int
	obsRevisions map[queryengine.StoreKey]int64
	obsWake      func(queryengine.StoreKey, int64)
}

var _ queryengine.SourceEvaluator = (*appWatchQueryEvaluator)(nil)

func newAppWatchQueryEvaluator(cfg appWatchEvaluatorConfig) *appWatchQueryEvaluator {
	return &appWatchQueryEvaluator{
		hostDB:       cfg.hostDB,
		catalog:      cfg.catalog,
		binder:       cfg.binder,
		liveResolve:  cfg.liveResolve,
		frames:       map[string]*workspace.Frame{},
		bindings:     map[string]map[string]WatchDatabaseBinding{},
		obsBySub:     map[string][]queryengine.StoreKey{},
		obsRefCount:  map[queryengine.StoreKey]int{},
		obsRevisions: map[queryengine.StoreKey]int64{},
	}
}

// RegisterSessionFrame binds the session's live workspace.Frame so every
// operand check guards against the live frame epoch and entry membership.
func (e *appWatchQueryEvaluator) RegisterSessionFrame(sessionID string, frame *workspace.Frame) {
	if sessionID == "" {
		return
	}
	e.frameMu.Lock()
	if frame == nil {
		delete(e.frames, sessionID)
	} else {
		e.frames[sessionID] = frame
	}
	e.frameMu.Unlock()
}

// BindManagedDatabase registers a managed, permission-projected binding for
// sessionID and operand. It never falls back to raw host storage paths.
func (e *appWatchQueryEvaluator) BindManagedDatabase(sessionID string, binding WatchDatabaseBinding) {
	if binding.Operand == "" {
		return
	}
	if binding.AttachmentID == "" {
		binding.AttachmentID = binding.Operand + "@" + binding.DBPath
	}
	e.bindMu.Lock()
	if e.bindings[sessionID] == nil {
		e.bindings[sessionID] = map[string]WatchDatabaseBinding{}
	}
	e.bindings[sessionID][binding.Operand] = binding
	e.bindMu.Unlock()
}

// SetObservedWakeHandler registers the callback invoked when an observed source
// advances while at least one subscription holds observed interest in it.
func (e *appWatchQueryEvaluator) SetObservedWakeHandler(fn func(queryengine.StoreKey, int64)) {
	e.obsMu.Lock()
	e.obsWake = fn
	e.obsMu.Unlock()
}

// NotifyObservedAdvance records a revision bump for an observed StoreKey and
// wakes the engine if any subscription currently holds interest in that key.
func (e *appWatchQueryEvaluator) NotifyObservedAdvance(key queryengine.StoreKey, revision int64) {
	e.obsMu.Lock()
	if revision > e.obsRevisions[key] {
		e.obsRevisions[key] = revision
	}
	interested := e.obsRefCount[key] > 0
	wake := e.obsWake
	e.obsMu.Unlock()
	if interested && wake != nil {
		wake(key, revision)
	}
}

func (e *appWatchQueryEvaluator) resolveBinding(ctx context.Context, route queryengine.RouteContext, operand string) (*WatchDatabaseBinding, error) {
	op := strings.TrimSpace(operand)
	if op == "" {
		return nil, errors.New("database operand is required")
	}
	// 1. Custom managed binder (production frame broker / test projected binder).
	if e.binder != nil {
		b, err := e.binder(ctx, route, op)
		if err != nil {
			return nil, err
		}
		if b != nil {
			return b, nil
		}
	}
	// 2. If a live workspace.Frame is registered for this session, verify operand
	//    membership and guard against frame staleness/rebind before resolving!
	var frameEpoch int64
	var frameEntryKey string
	e.frameMu.RLock()
	frame := e.frames[route.SessionID]
	e.frameMu.RUnlock()
	if frame != nil {
		name := strings.TrimPrefix(op, "$db/")
		entry, err := frame.Lookup(name)
		if err != nil {
			return nil, fmt.Errorf("operand %q not authorized in live workspace frame: %w", op, err)
		}
		if err := frame.Guard(ctx, []string{entry.Key}, func() error { return nil }); err != nil {
			return nil, fmt.Errorf("workspace frame guard failed for %q: %w", op, err)
		}
		frameEpoch = frame.Epoch()
		frameEntryKey = fmt.Sprintf("%s/%s@%d", frame.Namespace(), entry.Key, frameEpoch)
	}
	// 3. Managed bindings registered for this session (never falling back to raw b.storage.Path).
	e.bindMu.RLock()
	if sessMap := e.bindings[route.SessionID]; sessMap != nil {
		if b, ok := sessMap[op]; ok {
			e.bindMu.RUnlock()
			cp := b
			if frameEntryKey != "" {
				cp.AttachmentID = frameEntryKey
			}
			return &cp, nil
		}
	}
	e.bindMu.RUnlock()
	return nil, fmt.Errorf("database operand %q has no authorized managed binding for session %q", op, route.SessionID)
}

func openBoundReadConn(
	ctx context.Context,
	mainBinding *WatchDatabaseBinding,
	attached map[string]string,
	resolve func(string) (*WatchDatabaseBinding, error),
) (*sql.DB, *sql.Conn, map[string]string, []*WatchDatabaseBinding, func(), error) {
	if mainBinding == nil {
		return nil, nil, nil, nil, nil, errors.New("nil main database binding")
	}
	var dbConn *sql.DB
	var closeDB func() error
	var err error
	if mainBinding.OpenReadOnly != nil {
		dbConn, closeDB, err = mainBinding.OpenReadOnly(ctx)
	} else if mainBinding.DBPath != "" {
		dsn := "file:" + strings.ReplaceAll(url.PathEscape(mainBinding.DBPath), "%2F", "/") + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
		dbConn, err = sql.Open("sqlite", dsn)
		if err == nil {
			dbConn.SetMaxOpenConns(1)
			closeDB = dbConn.Close
		}
	} else {
		return nil, nil, nil, nil, nil, fmt.Errorf("binding for %q provides no readable database handle", mainBinding.Operand)
	}
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	conn, err := dbConn.Conn(ctx)
	if err != nil {
		if closeDB != nil {
			_ = closeDB()
		}
		return nil, nil, nil, nil, nil, err
	}
	cleanup := func() {
		_ = conn.Close()
		if closeDB != nil {
			_ = closeDB()
		}
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA query_only = ON"); err != nil {
		cleanup()
		return nil, nil, nil, nil, nil, err
	}

	attIDs := map[string]string{mainBinding.Operand: mainBinding.AttachmentID}
	allBindings := []*WatchDatabaseBinding{mainBinding}

	if len(attached) > 0 {
		aliases := make([]string, 0, len(attached))
		for alias := range attached {
			aliases = append(aliases, alias)
		}
		slices.Sort(aliases)
		for _, alias := range aliases {
			if !isSafeSQLIdent(alias) {
				cleanup()
				return nil, nil, nil, nil, nil, fmt.Errorf("invalid attach alias %q", alias)
			}
			attBinding, rErr := resolve(attached[alias])
			if rErr != nil {
				cleanup()
				return nil, nil, nil, nil, nil, rErr
			}
			if attBinding.DBPath == "" {
				cleanup()
				return nil, nil, nil, nil, nil, fmt.Errorf("attached binding %q has no attachable SQLite path", alias)
			}
			attURI := "file:" + strings.ReplaceAll(url.PathEscape(attBinding.DBPath), "%2F", "/") + "?mode=ro"
			escapedURI := strings.ReplaceAll(attURI, "'", "''")
			if _, aErr := conn.ExecContext(ctx, fmt.Sprintf(`ATTACH DATABASE '%s' AS "%s"`, escapedURI, alias)); aErr != nil {
				cleanup()
				return nil, nil, nil, nil, nil, fmt.Errorf("attach %s: %w", alias, aErr)
			}
			attIDs[attBinding.Operand] = attBinding.AttachmentID
			allBindings = append(allBindings, attBinding)
		}
	}
	return dbConn, conn, attIDs, allBindings, cleanup, nil
}

// prepareWithSQLiteAuthorizer installs SQLite's native authorizer on conn,
// prepares sqlText, collects independent AuthorizerFacts, and returns the
// prepared statement so callers can either close it (Authorize) or execute the
// EXACT authorized statement on the same connection (Evaluate).
func prepareWithSQLiteAuthorizer(ctx context.Context, conn *sql.Conn, sqlText string, withheld []string) (*sql.Stmt, sqlshape.AuthorizerFacts, error) {
	facts := sqlshape.AuthorizerFacts{Withheld: slices.Clone(withheld)}
	seenSchema := map[string]bool{}
	seenFunc := map[string]bool{}
	var denied bool

	regErr := conn.Raw(func(driverConn any) error {
		authReg, ok := driverConn.(sqlite.AuthorizerRegisterer)
		if !ok {
			return errors.New("sqlite driver does not expose RegisterAuthorizer")
		}
		return authReg.RegisterAuthorizer(func(code sqlite.AuthorizerActionCode, x, y, dbName, _ string) sqlite.AuthorizerReturnCode {
			switch code {
			case sqlite.AuthSelect, sqlite.AuthRecursive:
				return sqlite.AuthorizerOK
			case sqlite.AuthRead:
				sc := strings.ToLower(strings.TrimSpace(dbName))
				if sc == "" {
					sc = "main"
				}
				rel := strings.ToLower(strings.TrimSpace(x))
				col := strings.ToLower(strings.TrimSpace(y))
				if sc == "temp" {
					facts.TempObjects = append(facts.TempObjects, rel)
				} else {
					facts.Reads = append(facts.Reads, sqlshape.AuthorizerRead{
						Schema:   sc,
						Relation: rel,
						Column:   col,
					})
					if !seenSchema[sc] {
						seenSchema[sc] = true
						facts.Schemas = append(facts.Schemas, sc)
					}
				}
				return sqlite.AuthorizerOK
			case sqlite.AuthFunction:
				fn := strings.ToLower(strings.TrimSpace(y))
				if fn != "" && !seenFunc[fn] {
					seenFunc[fn] = true
					facts.Functions = append(facts.Functions, fn)
				}
				return sqlite.AuthorizerOK
			default:
				denied = true
				return sqlite.AuthorizerDeny
			}
		})
	})
	if regErr != nil {
		return nil, facts, regErr
	}
	clearAuth := func() {
		_ = conn.Raw(func(driverConn any) error {
			if authReg, ok := driverConn.(sqlite.AuthorizerRegisterer); ok {
				return authReg.RegisterAuthorizer(nil)
			}
			return nil
		})
	}
	stmt, prepErr := conn.PrepareContext(ctx, sqlText)
	clearAuth()
	if prepErr != nil {
		facts.Compiled = false
		facts.CompileError = prepErr.Error()
		if denied {
			facts.CompileError = "unauthorized SQLite operation: " + prepErr.Error()
		}
		return nil, facts, nil
	}
	facts.Compiled = true
	return stmt, facts, nil
}

func isSafeSQLIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || (i > 0 && c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

// Authorize compiles req.SQL on the managed read-only binding and its
// attachments under SQLite's native authorizer callback.
func (e *appWatchQueryEvaluator) Authorize(ctx context.Context, route queryengine.RouteContext, req sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
	if route.SessionID == "" || route.OwnerID == "" || route.VisibilityFingerprint == "" {
		return sqlshape.AuthorizerFacts{}, queryengine.ErrAuthorityRevoked
	}
	mainBinding, err := e.resolveBinding(ctx, route, req.Database)
	if err != nil {
		if errors.Is(err, queryengine.ErrAuthorityOutage) {
			return sqlshape.AuthorizerFacts{}, err
		}
		return sqlshape.AuthorizerFacts{Compiled: false, CompileError: err.Error()}, nil
	}
	_, conn, _, allBindings, cleanup, err := openBoundReadConn(ctx, mainBinding, req.Attached, func(op string) (*WatchDatabaseBinding, error) {
		return e.resolveBinding(ctx, route, op)
	})
	if err != nil {
		return sqlshape.AuthorizerFacts{Compiled: false, CompileError: err.Error()}, nil
	}
	defer cleanup()

	var withheld []string
	for _, b := range allBindings {
		withheld = append(withheld, b.Withheld...)
	}
	stmt, facts, err := prepareWithSQLiteAuthorizer(ctx, conn, req.SQL, withheld)
	if err != nil {
		return sqlshape.AuthorizerFacts{}, err
	}
	if stmt != nil {
		_ = stmt.Close()
	}
	return facts, nil
}

// ReadWatermark reads per-database revisions and occurrence watermarks under
// live managed bindings, propagating all watermark lookup failures cleanly.
func (e *appWatchQueryEvaluator) ReadWatermark(ctx context.Context, tx *sql.Tx, route queryengine.RouteContext, analysis *sqlshape.Analysis) (queryengine.PositionVector, queryengine.OccurrenceWatermark, error) {
	pos := queryengine.NewPositionVector()
	var occWM queryengine.OccurrenceWatermark
	if analysis == nil {
		return pos, occWM, nil
	}

	byDB := map[string][]sqlshape.RevisionInput{}
	for _, inp := range analysis.RevisionInputs {
		byDB[inp.Database] = append(byDB[inp.Database], inp)
	}
	for dbOp, inputs := range byDB {
		// Observed inputs read from the evaluator's observed revision map.
		var txInputs []sqlshape.RevisionInput
		for _, inp := range inputs {
			if inp.Contract == sqlshape.ContractObserved {
				k := queryengine.StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table}
				e.obsMu.Lock()
				pos.Entries[k] = e.obsRevisions[k]
				e.obsMu.Unlock()
				continue
			}
			txInputs = append(txInputs, inp)
		}
		if len(txInputs) == 0 {
			continue
		}
		binding, err := e.resolveBinding(ctx, route, dbOp)
		if err != nil {
			return pos, occWM, err
		}
		revs, rErr := readBindingRevisions(ctx, binding, collectTables(txInputs))
		if rErr != nil {
			return pos, occWM, rErr
		}
		for _, inp := range txInputs {
			pos.Entries[queryengine.StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table}] = revs[strings.ToLower(inp.Table)]
		}
	}

	// Occurrence watermark for ModeOccurrence: propagate errors (never silently ignore!).
	if analysis.Mode == sqlshape.ModeOccurrence && e.catalog != nil && len(analysis.ReadRelations) > 0 {
		schema, relName := splitQualifiedRel(analysis.ReadRelations[0])
		spec, ok := e.catalog.LookupRelation(schema, relName)
		if !ok || spec.OccurrenceKey == "" {
			return pos, occWM, fmt.Errorf("occurrence metadata unavailable for %s.%s", schema, relName)
		}
		dbOp := ""
		if len(analysis.RevisionInputs) > 0 {
			dbOp = analysis.RevisionInputs[0].Database
		}
		binding, err := e.resolveBinding(ctx, route, dbOp)
		if err != nil {
			return pos, occWM, err
		}
		wm, wErr := readOccurrenceWatermarkForBinding(ctx, binding, relName, spec.OccurrenceKey, spec.EpochColumn)
		if wErr != nil {
			return pos, occWM, fmt.Errorf("read occurrence watermark for %s.%s: %w", schema, relName, wErr)
		}
		occWM = wm
	}

	_ = tx
	return pos, occWM, nil
}

// Evaluate validates the ACTUAL executed statement (EvaluatedSQL) under SQLite's
// native authorizer on the managed binding connection, executes it with bound
// parameters inside one snapshot transaction, reads per-database revisions and
// occurrence watermarks in that same snapshot, and carries structured completeness,
// gaps, and attachment identities.
func (e *appWatchQueryEvaluator) Evaluate(ctx context.Context, route queryengine.RouteContext, sub *queryengine.Subscription) (queryengine.EvalSnapshot, error) {
	if sub == nil || sub.Analysis == nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: "missing subscription analysis"}
	}
	mainBinding, err := e.resolveBinding(ctx, route, sub.Request.Database)
	if err != nil {
		if errors.Is(err, queryengine.ErrAuthorityOutage) {
			return queryengine.EvalSnapshot{}, err
		}
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
	}
	_, conn, attIDs, allBindings, cleanup, err := openBoundReadConn(ctx, mainBinding, sub.Request.Attached, func(op string) (*WatchDatabaseBinding, error) {
		return e.resolveBinding(ctx, route, op)
	})
	if err != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
	}
	defer cleanup()

	// Check binding completeness and withheld relations.
	complete := true
	var incompleteReasons []string
	var withheld []string
	for _, b := range allBindings {
		if !b.Complete {
			complete = false
			if b.IncompleteReason != "" {
				incompleteReasons = append(incompleteReasons, b.IncompleteReason)
			}
			incompleteReasons = append(incompleteReasons, b.Gaps...)
		}
		withheld = append(withheld, b.Withheld...)
	}

	// Validate and prepare the ACTUAL executed statement (EvaluatedSQL) on THIS
	// exact connection under SQLite's native authorizer!
	evalSQL := sub.Analysis.EvaluatedSQL
	if evalSQL == "" {
		evalSQL = sub.Request.SQL
	}
	stmt, facts, authErr := prepareWithSQLiteAuthorizer(ctx, conn, evalSQL, withheld)
	if authErr != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: authErr.Error()}
	}
	if !facts.Compiled || stmt == nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: "authorized prepare failed: " + facts.CompileError}
	}
	defer func() { _ = stmt.Close() }()

	if _, ref := sqlshape.Analyze(sqlshape.AnalyzeRequest{
		SQL:         evalSQL,
		Database:    sub.Request.Database,
		Attached:    sub.Request.Attached,
		Mode:        sub.Request.Mode,
		On:          sub.Request.On,
		Keys:        sub.Request.Keys,
		Since:       sub.Request.Since,
		Params:      sub.Request.Params,
		Standing:    sub.Request.Standing,
		Destination: sub.Request.Destination,
		ReAdmission: true,
	}, e.catalog, facts); ref != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: "executed statement refused: " + ref.Error()}
	}

	// Begin ONE consistent read snapshot for revisions, query rows, and occurrence watermark.
	if _, err := conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
	}
	defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()

	// 1. Read per-database revisions in this snapshot.
	pos := queryengine.NewPositionVector()
	schemaByDB := map[string]string{sub.Request.Database: "main"}
	for alias, dbOp := range sub.Request.Attached {
		schemaByDB[dbOp] = alias
	}
	for _, inp := range sub.Analysis.RevisionInputs {
		k := queryengine.StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table}
		if inp.Contract == sqlshape.ContractObserved {
			e.obsMu.Lock()
			pos.Entries[k] = e.obsRevisions[k]
			e.obsMu.Unlock()
			continue
		}
		sc := schemaByDB[inp.Database]
		if sc == "" {
			sc = "main"
		}
		rev, rErr := readSchemaTableRevisionConn(ctx, conn, sc, inp.Table)
		if rErr != nil {
			return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: rErr.Error()}
		}
		pos.Entries[k] = rev
	}

	// 2. Execute the EXACT authorized prepared statement with bound parameters.
	args := make([]any, len(sub.Request.Params))
	for i, pv := range sub.Request.Params {
		args[i] = pv.Any()
	}
	rows, err := stmt.QueryContext(ctx, args...)
	if err != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
	}
	defer func() { _ = rows.Close() }()

	cols, err := rows.Columns()
	if err != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
	}

	occSeqIdx, occEpochIdx := -1, -1
	var occSchema, occRelName, occKeyCol, occEpochCol string
	if sub.Analysis.Mode == sqlshape.ModeOccurrence && e.catalog != nil && len(sub.Analysis.ReadRelations) > 0 {
		sc, rel := splitQualifiedRel(sub.Analysis.ReadRelations[0])
		if spec, ok := e.catalog.LookupRelation(sc, rel); ok {
			occSchema = sc
			occRelName = rel
			occKeyCol = spec.OccurrenceKey
			occEpochCol = spec.EpochColumn
			for i, c := range cols {
				if occKeyCol != "" && strings.EqualFold(c, occKeyCol) {
					occSeqIdx = i
				}
				if occEpochCol != "" && strings.EqualFold(c, occEpochCol) {
					occEpochIdx = i
				}
			}
		}
	}

	var resultRows []queryengine.Row
	rawVals := make([]any, len(cols))
	scanDest := make([]any, len(cols))
	for i := range rawVals {
		scanDest[i] = &rawVals[i]
	}
	for rows.Next() {
		if len(resultRows) >= queryengine.MaxEvaluationRows {
			return queryengine.EvalSnapshot{}, &queryengine.EvalError{
				Code:    queryengine.EvalErrBudget,
				Limit:   "rows",
				Message: "evaluation exceeded maximum row budget",
			}
		}
		if err := rows.Scan(scanDest...); err != nil {
			return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
		}
		typed := make([]sqlshape.ParamValue, len(cols))
		for i, v := range rawVals {
			typed[i] = anyToParamValue(v)
		}
		r := queryengine.Row{
			Values:      typed,
			Persistable: true,
		}
		if occSeqIdx >= 0 && typed[occSeqIdx].Type == sqlshape.ParamInteger {
			r.OccurrenceSeq = typed[occSeqIdx].Int64
		}
		if occEpochIdx >= 0 && typed[occEpochIdx].Type == sqlshape.ParamText {
			r.OccurrenceEpoch = typed[occEpochIdx].Text
		}
		resultRows = append(resultRows, r)
	}
	if err := rows.Err(); err != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
	}

	snap := queryengine.EvalSnapshot{
		Columns:               cols,
		Rows:                  resultRows,
		Complete:              complete,
		IncompleteReason:      strings.Join(incompleteReasons, "; "),
		Position:              pos,
		VisibilityFingerprint: route.VisibilityFingerprint,
		AttachmentIDs:         attIDs,
		WallClock:             time.Now().UTC(),
	}

	// 3. Occurrence watermark in the SAME snapshot using actual schema (NEVER hardcoded "main"
	//    and NEVER leaving Complete: true on lookup failure!).
	if sub.Analysis.Mode == sqlshape.ModeOccurrence {
		if occRelName == "" || occKeyCol == "" {
			return queryengine.EvalSnapshot{}, &queryengine.EvalError{
				Code:    queryengine.EvalErrSQLError,
				Message: "occurrence key metadata unavailable",
			}
		}
		wm, wErr := readOccurrenceWatermarkConn(ctx, conn, occSchema, occRelName, occKeyCol, occEpochCol)
		if wErr != nil {
			return queryengine.EvalSnapshot{}, &queryengine.EvalError{
				Code:    queryengine.EvalErrSQLError,
				Message: fmt.Sprintf("occurrence watermark lookup failed for %s.%s: %v", occSchema, occRelName, wErr),
			}
		}
		snap.OccurrenceEpoch = wm.Epoch
		snap.OldestRetainedSeq = wm.OldestRetainedSeq
		snap.LatestOccurrenceSeq = wm.LatestSeq
	}
	return snap, nil
}

// ValidateBasis re-resolves live authority AND attachment identities so root
// rebinds, frame epoch changes, or permission narrowing reject stale snapshots.
func (e *appWatchQueryEvaluator) ValidateBasis(ctx context.Context, route queryengine.RouteContext, snap queryengine.EvalSnapshot) (bool, error) {
	if snap.VisibilityFingerprint == "" || route.VisibilityFingerprint == "" {
		return false, nil
	}
	if snap.VisibilityFingerprint != route.VisibilityFingerprint {
		return false, nil
	}
	if e.liveResolve != nil {
		live, err := e.liveResolve(ctx, &queryengine.Subscription{Route: route})
		if err != nil {
			if errors.Is(err, queryengine.ErrAuthorityOutage) {
				return false, err
			}
			return false, nil
		}
		if live.VisibilityFingerprint == "" || live.VisibilityFingerprint != snap.VisibilityFingerprint {
			return false, nil
		}
	}
	for op, expectedID := range snap.AttachmentIDs {
		liveBinding, err := e.resolveBinding(ctx, route, op)
		if err != nil {
			if errors.Is(err, queryengine.ErrAuthorityOutage) {
				return false, err
			}
			return false, nil
		}
		if liveBinding.AttachmentID != expectedID {
			return false, nil
		}
	}
	return true, nil
}

func (e *appWatchQueryEvaluator) RegisterObservedInterest(_ context.Context, subID string, inputs []sqlshape.RevisionInput) (map[queryengine.StoreKey]int64, error) {
	e.obsMu.Lock()
	defer e.obsMu.Unlock()
	wm := map[queryengine.StoreKey]int64{}
	var keys []queryengine.StoreKey
	for _, inp := range inputs {
		if inp.Contract != sqlshape.ContractObserved {
			continue
		}
		k := queryengine.StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table}
		keys = append(keys, k)
		e.obsRefCount[k]++
		wm[k] = e.obsRevisions[k]
	}
	if len(keys) > 0 {
		e.obsBySub[subID] = keys
	}
	return wm, nil
}

func (e *appWatchQueryEvaluator) ReleaseObservedInterest(_ context.Context, subID string) error {
	e.obsMu.Lock()
	defer e.obsMu.Unlock()
	for _, k := range e.obsBySub[subID] {
		e.obsRefCount[k]--
		if e.obsRefCount[k] <= 0 {
			delete(e.obsRefCount, k)
		}
	}
	delete(e.obsBySub, subID)
	return nil
}

func (e *appWatchQueryEvaluator) CheckKnownKeys(ctx context.Context, route queryengine.RouteContext, analysis *sqlshape.Analysis) (map[string]bool, error) {
	if analysis == nil || len(analysis.BoundIDs) == 0 {
		return nil, nil
	}
	dbOp := ""
	if len(analysis.RevisionInputs) > 0 {
		dbOp = analysis.RevisionInputs[0].Database
	}
	binding, err := e.resolveBinding(ctx, route, dbOp)
	if err != nil {
		return nil, err
	}
	_, conn, _, _, cleanup, err := openBoundReadConn(ctx, binding, nil, nil)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	known := map[string]bool{}
	for rel, vals := range analysis.BoundIDs {
		_, bare := splitQualifiedRel(rel)
		if !isSafeSQLIdent(bare) {
			continue
		}
		for _, v := range vals {
			var one int
			err := conn.QueryRowContext(ctx, fmt.Sprintf(`SELECT 1 FROM "%s" WHERE id = ?1 LIMIT 1`, bare), v.Any()).Scan(&one)
			key := rel + ":" + sqlshape.FormatSQLLiteral(v)
			known[key] = err == nil
		}
	}
	return known, nil
}

func collectTables(inputs []sqlshape.RevisionInput) []string {
	out := make([]string, 0, len(inputs))
	for _, inp := range inputs {
		if inp.Table != "" {
			out = append(out, inp.Table)
		}
	}
	return out
}

func splitQualifiedRel(key string) (schema, rel string) {
	if s, r, ok := strings.Cut(key, "."); ok {
		return s, r
	}
	return "main", key
}

func readBindingRevisions(ctx context.Context, binding *WatchDatabaseBinding, tables []string) (map[string]int64, error) {
	_, conn, _, _, cleanup, err := openBoundReadConn(ctx, binding, nil, nil)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if _, err := conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return nil, err
	}
	defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()
	out := make(map[string]int64, len(tables))
	for _, tbl := range tables {
		rev, rErr := readSchemaTableRevisionConn(ctx, conn, "main", tbl)
		if rErr != nil {
			return nil, rErr
		}
		out[strings.ToLower(tbl)] = rev
	}
	return out, nil
}

func readSchemaTableRevisionConn(ctx context.Context, conn *sql.Conn, schema, table string) (int64, error) {
	if !isSafeSQLIdent(schema) {
		return 0, fmt.Errorf("invalid schema %q", schema)
	}
	low := strings.ToLower(strings.TrimSpace(table))
	var rev int64
	err := conn.QueryRowContext(ctx, fmt.Sprintf(`SELECT revision FROM "%s".watch_table_revisions WHERE table_name = ?1`, schema), low).Scan(&rev)
	if err == nil {
		return rev, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if strings.Contains(strings.ToLower(err.Error()), "no such table") {
		var dv int64
		if pErr := conn.QueryRowContext(ctx, fmt.Sprintf(`PRAGMA "%s".data_version`, schema)).Scan(&dv); pErr == nil {
			return dv, nil
		}
		return 0, nil
	}
	return 0, err
}

func readOccurrenceWatermarkForBinding(ctx context.Context, binding *WatchDatabaseBinding, table, keyCol, epochCol string) (queryengine.OccurrenceWatermark, error) {
	_, conn, _, _, cleanup, err := openBoundReadConn(ctx, binding, nil, nil)
	if err != nil {
		return queryengine.OccurrenceWatermark{}, err
	}
	defer cleanup()
	if _, err := conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return queryengine.OccurrenceWatermark{}, err
	}
	defer func() { _, _ = conn.ExecContext(ctx, "ROLLBACK") }()
	return readOccurrenceWatermarkConn(ctx, conn, "main", table, keyCol, epochCol)
}

func readOccurrenceWatermarkConn(ctx context.Context, conn *sql.Conn, schema, table, keyCol, epochCol string) (queryengine.OccurrenceWatermark, error) {
	if !isSafeSQLIdent(schema) || !isSafeSQLIdent(table) || !isSafeSQLIdent(keyCol) {
		return queryengine.OccurrenceWatermark{}, fmt.Errorf("unsafe occurrence identifier")
	}
	var minSeq, maxSeq sql.NullInt64
	if err := conn.QueryRowContext(ctx, fmt.Sprintf(`SELECT MIN("%s"), MAX("%s") FROM "%s"."%s"`, keyCol, keyCol, schema, table)).Scan(&minSeq, &maxSeq); err != nil {
		return queryengine.OccurrenceWatermark{}, err
	}
	wm := queryengine.OccurrenceWatermark{
		OldestRetainedSeq: minSeq.Int64,
		LatestSeq:         maxSeq.Int64,
	}
	if epochCol != "" && isSafeSQLIdent(epochCol) && maxSeq.Valid {
		var ep sql.NullString
		if err := conn.QueryRowContext(ctx, fmt.Sprintf(`SELECT "%s" FROM "%s"."%s" WHERE "%s" = ?1 LIMIT 1`, epochCol, schema, table, keyCol), maxSeq.Int64).Scan(&ep); err != nil {
			return queryengine.OccurrenceWatermark{}, err
		}
		wm.Epoch = ep.String
	}
	return wm, nil
}

func anyToParamValue(v any) sqlshape.ParamValue {
	switch x := v.(type) {
	case nil:
		return sqlshape.NullParam()
	case int64:
		return sqlshape.IntParam(x)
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
