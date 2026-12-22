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
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"modernc.org/sqlite"
)

type appWatchEvaluatorConfig struct {
	hostDB      *db.Store
	hostDBPath  string
	catalog     sqlshape.CatalogView
	liveResolve func(ctx context.Context, sub *queryengine.Subscription) (queryengine.RouteContext, error)
}

// appWatchQueryEvaluator executes real read-only SQLite authorization and query
// evaluation against the bound database and attachments, tracks per-database
// revisions and occurrence watermarks, and manages observed-interest lifecycles.
type appWatchQueryEvaluator struct {
	hostDB      *db.Store
	hostDBPath  string
	catalog     sqlshape.CatalogView
	liveResolve func(ctx context.Context, sub *queryengine.Subscription) (queryengine.RouteContext, error)

	bindMu   sync.RWMutex
	bindings map[string]map[string]string // sessionID -> operand -> sqlite file path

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
		hostDBPath:   cfg.hostDBPath,
		catalog:      cfg.catalog,
		liveResolve:  cfg.liveResolve,
		bindings:     map[string]map[string]string{},
		obsBySub:     map[string][]queryengine.StoreKey{},
		obsRefCount:  map[queryengine.StoreKey]int{},
		obsRevisions: map[queryengine.StoreKey]int64{},
	}
}

// BindDatabase associates a logical operand (e.g. "$db/records.db" or
// "$db/root-a.db") with a concrete SQLite database path for sessionID (or ""
// for a global fallback binding).
func (e *appWatchQueryEvaluator) BindDatabase(sessionID, operand, dbPath string) {
	if operand == "" || dbPath == "" {
		return
	}
	e.bindMu.Lock()
	if e.bindings[sessionID] == nil {
		e.bindings[sessionID] = map[string]string{}
	}
	e.bindings[sessionID][operand] = dbPath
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

func (e *appWatchQueryEvaluator) resolveDBPath(sessionID, operand string) (string, error) {
	op := strings.TrimSpace(operand)
	if op == "" {
		op = "$db/records.db"
	}
	e.bindMu.RLock()
	if sessMap := e.bindings[sessionID]; sessMap != nil {
		if p, ok := sessMap[op]; ok && p != "" {
			e.bindMu.RUnlock()
			return p, nil
		}
	}
	if globalMap := e.bindings[""]; globalMap != nil {
		if p, ok := globalMap[op]; ok && p != "" {
			e.bindMu.RUnlock()
			return p, nil
		}
	}
	e.bindMu.RUnlock()
	if (op == "$db/records.db" || op == "records.db") && e.hostDBPath != "" {
		return e.hostDBPath, nil
	}
	return "", fmt.Errorf("database operand %q is not bound to an accessible SQLite store", operand)
}

func openReadOnlyBoundConn(ctx context.Context, mainPath string, attached map[string]string, resolve func(string) (string, error)) (*sql.DB, *sql.Conn, error) {
	dsn := "file:" + url.PathEscape(mainPath) + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	// Preserve slashes in file URI paths for SQLite.
	dsn = strings.ReplaceAll(dsn, "%2F", "/")
	dbConn, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, nil, err
	}
	dbConn.SetMaxOpenConns(1)
	conn, err := dbConn.Conn(ctx)
	if err != nil {
		_ = dbConn.Close()
		return nil, nil, err
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA query_only = ON"); err != nil {
		_ = conn.Close()
		_ = dbConn.Close()
		return nil, nil, err
	}
	if len(attached) > 0 {
		aliases := make([]string, 0, len(attached))
		for alias := range attached {
			aliases = append(aliases, alias)
		}
		slices.Sort(aliases)
		for _, alias := range aliases {
			if !isSafeSQLIdent(alias) {
				_ = conn.Close()
				_ = dbConn.Close()
				return nil, nil, fmt.Errorf("invalid attach alias %q", alias)
			}
			attPath, rErr := resolve(attached[alias])
			if rErr != nil {
				_ = conn.Close()
				_ = dbConn.Close()
				return nil, nil, rErr
			}
			attURI := "file:" + strings.ReplaceAll(url.PathEscape(attPath), "%2F", "/") + "?mode=ro"
			escapedURI := strings.ReplaceAll(attURI, "'", "''")
			if _, aErr := conn.ExecContext(ctx, fmt.Sprintf(`ATTACH DATABASE '%s' AS "%s"`, escapedURI, alias)); aErr != nil {
				_ = conn.Close()
				_ = dbConn.Close()
				return nil, nil, fmt.Errorf("attach %s: %w", alias, aErr)
			}
		}
	}
	return dbConn, conn, nil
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

// Authorize compiles req.SQL on the actual bound read-only SQLite database and
// its attachments under SQLite's native authorizer callback, denying all writes
// and DDL and recording exact SQLITE_READ, SQLITE_FUNCTION, schema, and temp facts.
func (e *appWatchQueryEvaluator) Authorize(ctx context.Context, route queryengine.RouteContext, req sqlshape.AnalyzeRequest) (sqlshape.AuthorizerFacts, error) {
	if route.SessionID == "" || route.OwnerID == "" || route.VisibilityFingerprint == "" {
		return sqlshape.AuthorizerFacts{}, queryengine.ErrAuthorityRevoked
	}
	mainPath, err := e.resolveDBPath(route.SessionID, req.Database)
	if err != nil {
		return sqlshape.AuthorizerFacts{Compiled: false, CompileError: err.Error()}, nil
	}
	dbConn, conn, err := openReadOnlyBoundConn(ctx, mainPath, req.Attached, func(op string) (string, error) {
		return e.resolveDBPath(route.SessionID, op)
	})
	if err != nil {
		return sqlshape.AuthorizerFacts{Compiled: false, CompileError: err.Error()}, nil
	}
	defer func() {
		_ = conn.Close()
		_ = dbConn.Close()
	}()

	facts := sqlshape.AuthorizerFacts{}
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
		return sqlshape.AuthorizerFacts{}, regErr
	}
	defer func() {
		_ = conn.Raw(func(driverConn any) error {
			if authReg, ok := driverConn.(sqlite.AuthorizerRegisterer); ok {
				return authReg.RegisterAuthorizer(nil)
			}
			return nil
		})
	}()

	stmt, prepErr := conn.PrepareContext(ctx, req.SQL)
	if prepErr != nil {
		facts.Compiled = false
		facts.CompileError = prepErr.Error()
		if denied {
			facts.CompileError = "unauthorized SQLite operation: " + prepErr.Error()
		}
		return facts, nil
	}
	_ = stmt.Close()
	facts.Compiled = true
	return facts, nil
}

// ReadWatermark reads per-database revisions (never collapsing distinct
// databases onto one table lookup) and occurrence watermarks inside a consistent
// snapshot.
func (e *appWatchQueryEvaluator) ReadWatermark(ctx context.Context, tx *sql.Tx, route queryengine.RouteContext, analysis *sqlshape.Analysis) (queryengine.PositionVector, queryengine.OccurrenceWatermark, error) {
	pos := queryengine.NewPositionVector()
	var occWM queryengine.OccurrenceWatermark
	if analysis == nil {
		return pos, occWM, nil
	}

	// Group RevisionInputs by database operand so each database reads its OWN revisions.
	byDB := map[string][]sqlshape.RevisionInput{}
	for _, inp := range analysis.RevisionInputs {
		byDB[inp.Database] = append(byDB[inp.Database], inp)
	}
	for dbOp, inputs := range byDB {
		dbPath, err := e.resolveDBPath(route.SessionID, dbOp)
		if err != nil {
			// If dbOp is empty and tx is the host DB transaction, read host revisions directly.
			if dbOp == "" && tx != nil {
				tables := collectTables(inputs)
				revs, rErr := db.ReadTableRevisions(ctx, tx, tables)
				if rErr != nil {
					return pos, occWM, rErr
				}
				for _, inp := range inputs {
					pos.Entries[queryengine.StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table}] = revs[strings.ToLower(inp.Table)]
				}
				continue
			}
			return pos, occWM, err
		}
		if dbPath == e.hostDBPath && tx != nil {
			tables := collectTables(inputs)
			revs, rErr := db.ReadTableRevisions(ctx, tx, tables)
			if rErr != nil {
				return pos, occWM, rErr
			}
			for _, inp := range inputs {
				pos.Entries[queryengine.StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table}] = revs[strings.ToLower(inp.Table)]
			}
			continue
		}
		revs, rErr := readDatabaseRevisionsStandalone(ctx, dbPath, collectTables(inputs))
		if rErr != nil {
			return pos, occWM, rErr
		}
		for _, inp := range inputs {
			pos.Entries[queryengine.StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table}] = revs[strings.ToLower(inp.Table)]
		}
	}

	// Occurrence watermark for ModeOccurrence.
	if analysis.Mode == sqlshape.ModeOccurrence && e.catalog != nil && len(analysis.ReadRelations) > 0 {
		relKey := analysis.ReadRelations[0]
		schema, relName := splitQualifiedRel(relKey)
		if spec, ok := e.catalog.LookupRelation(schema, relName); ok && spec.OccurrenceKey != "" {
			dbOp := ""
			if len(analysis.RevisionInputs) > 0 {
				dbOp = analysis.RevisionInputs[0].Database
			}
			if dbPath, err := e.resolveDBPath(route.SessionID, dbOp); err == nil {
				wm, wErr := readOccurrenceWatermarkStandalone(ctx, dbPath, relName, spec.OccurrenceKey, spec.EpochColumn)
				if wErr == nil {
					occWM = wm
				}
			}
		}
	}

	return pos, occWM, nil
}

// Evaluate executes the subscription's SQL with bound parameters against the
// bound read-only SQLite database and its attachments inside one snapshot
// transaction, returning real rows, per-database revisions, and occurrence metadata.
func (e *appWatchQueryEvaluator) Evaluate(ctx context.Context, route queryengine.RouteContext, sub *queryengine.Subscription) (queryengine.EvalSnapshot, error) {
	if sub == nil || sub.Analysis == nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: "missing subscription analysis"}
	}
	mainPath, err := e.resolveDBPath(route.SessionID, sub.Request.Database)
	if err != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
	}
	dbConn, conn, err := openReadOnlyBoundConn(ctx, mainPath, sub.Request.Attached, func(op string) (string, error) {
		return e.resolveDBPath(route.SessionID, op)
	})
	if err != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
	}
	defer func() {
		_ = conn.Close()
		_ = dbConn.Close()
	}()

	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Read consistent per-database revisions inside the SAME read transaction.
	pos := queryengine.NewPositionVector()
	schemaByDB := map[string]string{sub.Request.Database: "main"}
	for alias, dbOp := range sub.Request.Attached {
		schemaByDB[dbOp] = alias
	}
	for _, inp := range sub.Analysis.RevisionInputs {
		sc := schemaByDB[inp.Database]
		if sc == "" {
			sc = "main"
		}
		rev, rErr := readSchemaTableRevisionTx(ctx, tx, sc, inp.Table)
		if rErr != nil {
			return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: rErr.Error()}
		}
		pos.Entries[queryengine.StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table}] = rev
	}

	// 2. Bind typed parameters and execute the actual SQL query.
	evalSQL := sub.Analysis.EvaluatedSQL
	if evalSQL == "" {
		evalSQL = sub.Request.SQL
	}
	args := make([]any, len(sub.Request.Params))
	for i, pv := range sub.Request.Params {
		args[i] = pv.Any()
	}
	rows, err := tx.QueryContext(ctx, evalSQL, args...)
	if err != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
	}
	defer func() { _ = rows.Close() }()

	cols, err := rows.Columns()
	if err != nil {
		return queryengine.EvalSnapshot{}, &queryengine.EvalError{Code: queryengine.EvalErrSQLError, Message: err.Error()}
	}

	// Determine occurrence columns if ModeOccurrence.
	occSeqIdx, occEpochIdx := -1, -1
	var occRelName, occKeyCol, occEpochCol string
	if sub.Analysis.Mode == sqlshape.ModeOccurrence && e.catalog != nil && len(sub.Analysis.ReadRelations) > 0 {
		sc, rel := splitQualifiedRel(sub.Analysis.ReadRelations[0])
		if spec, ok := e.catalog.LookupRelation(sc, rel); ok {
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
		Complete:              true,
		Position:              pos,
		VisibilityFingerprint: route.VisibilityFingerprint,
		WallClock:             time.Now().UTC(),
	}
	if occRelName != "" && occKeyCol != "" {
		if wm, wErr := readOccurrenceWatermarkTx(ctx, tx, "main", occRelName, occKeyCol, occEpochCol); wErr == nil {
			snap.OccurrenceEpoch = wm.Epoch
			snap.OldestRetainedSeq = wm.OldestRetainedSeq
			snap.LatestOccurrenceSeq = wm.LatestSeq
		}
	}
	return snap, nil
}

// ValidateBasis re-resolves live authority for route and rejects any basis whose
// visibility fingerprint diverged from live principal/grants/workspace/root state.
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
	return true, nil
}

// RegisterObservedInterest tracks ref-counted observed-source interest for subID
// and returns the current revision watermark per observed StoreKey.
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

// ReleaseObservedInterest decrements observed-source ref-counts for subID.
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

// CheckKnownKeys checks whether bound IDs in analysis currently exist in the
// bound database.
func (e *appWatchQueryEvaluator) CheckKnownKeys(ctx context.Context, route queryengine.RouteContext, analysis *sqlshape.Analysis) (map[string]bool, error) {
	if analysis == nil || len(analysis.BoundIDs) == 0 {
		return nil, nil
	}
	dbOp := ""
	if len(analysis.RevisionInputs) > 0 {
		dbOp = analysis.RevisionInputs[0].Database
	}
	dbPath, err := e.resolveDBPath(route.SessionID, dbOp)
	if err != nil {
		return nil, err
	}
	dbConn, conn, err := openReadOnlyBoundConn(ctx, dbPath, nil, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = conn.Close()
		_ = dbConn.Close()
	}()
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

func readDatabaseRevisionsStandalone(ctx context.Context, dbPath string, tables []string) (map[string]int64, error) {
	dbConn, conn, err := openReadOnlyBoundConn(ctx, dbPath, nil, nil)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = conn.Close()
		_ = dbConn.Close()
	}()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	out := make(map[string]int64, len(tables))
	for _, tbl := range tables {
		rev, rErr := readSchemaTableRevisionTx(ctx, tx, "main", tbl)
		if rErr != nil {
			return nil, rErr
		}
		out[strings.ToLower(tbl)] = rev
	}
	return out, nil
}

func readSchemaTableRevisionTx(ctx context.Context, tx *sql.Tx, schema, table string) (int64, error) {
	if !isSafeSQLIdent(schema) {
		return 0, fmt.Errorf("invalid schema %q", schema)
	}
	low := strings.ToLower(strings.TrimSpace(table))
	var rev int64
	err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT revision FROM "%s".watch_table_revisions WHERE table_name = ?1`, schema), low).Scan(&rev)
	if err == nil {
		return rev, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	// If the attached/root database has no watch_table_revisions table, fall back
	// to its SQLite data_version + total change counter via PRAGMA data_version.
	if strings.Contains(strings.ToLower(err.Error()), "no such table") {
		var dv int64
		if pErr := tx.QueryRowContext(ctx, fmt.Sprintf(`PRAGMA "%s".data_version`, schema)).Scan(&dv); pErr == nil {
			return dv, nil
		}
		return 0, nil
	}
	return 0, err
}

func readOccurrenceWatermarkStandalone(ctx context.Context, dbPath, table, keyCol, epochCol string) (queryengine.OccurrenceWatermark, error) {
	dbConn, conn, err := openReadOnlyBoundConn(ctx, dbPath, nil, nil)
	if err != nil {
		return queryengine.OccurrenceWatermark{}, err
	}
	defer func() {
		_ = conn.Close()
		_ = dbConn.Close()
	}()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return queryengine.OccurrenceWatermark{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return readOccurrenceWatermarkTx(ctx, tx, "main", table, keyCol, epochCol)
}

func readOccurrenceWatermarkTx(ctx context.Context, tx *sql.Tx, schema, table, keyCol, epochCol string) (queryengine.OccurrenceWatermark, error) {
	if !isSafeSQLIdent(schema) || !isSafeSQLIdent(table) || !isSafeSQLIdent(keyCol) {
		return queryengine.OccurrenceWatermark{}, fmt.Errorf("unsafe occurrence identifier")
	}
	var minSeq, maxSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT MIN("%s"), MAX("%s") FROM "%s"."%s"`, keyCol, keyCol, schema, table)).Scan(&minSeq, &maxSeq); err != nil {
		return queryengine.OccurrenceWatermark{}, err
	}
	wm := queryengine.OccurrenceWatermark{
		OldestRetainedSeq: minSeq.Int64,
		LatestSeq:         maxSeq.Int64,
	}
	if epochCol != "" && isSafeSQLIdent(epochCol) && maxSeq.Valid {
		var ep sql.NullString
		if err := tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT "%s" FROM "%s"."%s" WHERE "%s" = ?1 LIMIT 1`, epochCol, schema, table, keyCol), maxSeq.Int64).Scan(&ep); err == nil {
			wm.Epoch = ep.String
		}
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
