package hardeningtest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite"
)

// ModuleDecision classifies a SQLite module name from pragma_module_list.
func ModuleDecision(name string) hardening.PolicyDecision {
	if slices.Contains(hardening.Policy().ApprovedModules, strings.ToLower(name)) {
		return hardening.DecisionApproved
	}
	return hardening.DecisionRefused
}

// InternalTablesFromStore initializes a real internal database via internal/db
// and enumerates every user table from SQLite's own sqlite_master catalog.
func InternalTablesFromStore(ctx context.Context, dbPath string) ([]string, error) {
	store, err := db.OpenWithOptions(ctx, dbPath, db.UpgradeHooks{}, db.StoreOptions{FastTestSync: true})
	if err != nil {
		return nil, fmt.Errorf("open internal store: %w", err)
	}
	defer func() { _ = store.Close() }() //nolint:contextcheck // db.Store.Close takes no context.
	rows, err := store.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("enumerate internal sqlite_master: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(tables) == 0 {
		return nil, errors.New("initialized internal store exposed no tables")
	}
	return tables, nil
}

// CheckKnownGood runs live.KnownGoodSQL through live.Eval and confirms it
// succeeds with the expected output.
func CheckKnownGood(ctx context.Context, live *LiveConnection, phase string) error {
	if live.KnownGoodSQL == "" {
		return fmt.Errorf("route %s has empty KnownGoodSQL", live.Route)
	}
	out, err := live.Eval(ctx, live.KnownGoodSQL)
	if err != nil {
		return fmt.Errorf("route %s known-good (%s) failed: %w", live.Route, phase, err)
	}
	if out != live.WantKnownGood {
		return fmt.Errorf("route %s known-good (%s) got %q, want %q", live.Route, phase, out, live.WantKnownGood)
	}
	return nil
}

// CheckLimits reads back every SQLITE_LIMIT_* on c and verifies both value
// compliance and closure over the driver's limit enumeration.
func CheckLimits(c *sql.Conn) error {
	table := hardening.Limits()
	byID := make(map[int]hardening.LimitRow, len(table))
	maxID := -1
	for _, row := range table {
		byID[row.ID] = row
		if row.ID > maxID {
			maxID = row.ID
		}
		got, err := sqlite.Limit(c, row.ID, -1)
		if err != nil {
			return fmt.Errorf("read %s (%d): %w", row.Name, row.ID, err)
		}
		if got < 0 || got > row.Value {
			return fmt.Errorf("%s (%d) = %d exceeds hardening cap %d", row.Name, row.ID, got, row.Value)
		}
	}
	for id := 0; id <= maxID+4; id++ {
		got, err := sqlite.Limit(c, id, -1)
		if err != nil || got < 0 {
			continue
		}
		if _, ok := byID[id]; !ok {
			return fmt.Errorf("driver exposes undeclared SQLITE_LIMIT id %d (value %d)", id, got)
		}
	}
	return nil
}

// CheckLimitBoundaries exercises SQLITE_LIMIT_* caps directly through live.Eval
// so limit enforcement is verified on the live route, not only via readback.
func CheckLimitBoundaries(ctx context.Context, live *LiveConnection) error {
	overSQL := "SELECT '" + strings.Repeat("a", hardening.MaxSQL+32) + "'"
	if _, err := live.Eval(ctx, overSQL); err == nil {
		return fmt.Errorf("route %s admitted SQL exceeding SQLITE_LIMIT_SQL_LENGTH", live.Route)
	}
	cols := make([]string, hardening.MaxColumns+1)
	for i := range cols {
		cols[i] = "1"
	}
	if _, err := live.Eval(ctx, "SELECT "+strings.Join(cols, ",")); err == nil {
		return fmt.Errorf("route %s admitted query exceeding SQLITE_LIMIT_COLUMN", live.Route)
	}
	depth := hardening.MaxExprDepth + 15
	expr := strings.Repeat("1+", depth) + "1"
	if _, err := live.Eval(ctx, "SELECT "+expr); err == nil {
		return fmt.Errorf("route %s admitted expression exceeding SQLITE_LIMIT_EXPR_DEPTH", live.Route)
	}
	terms := make([]string, hardening.MaxCompoundSelect+2)
	for i := range terms {
		terms[i] = "SELECT 1"
	}
	if _, err := live.Eval(ctx, strings.Join(terms, " UNION ALL ")); err == nil {
		return fmt.Errorf("route %s admitted compound exceeding SQLITE_LIMIT_COMPOUND_SELECT", live.Route)
	}
	if _, err := live.Eval(ctx, "SELECT zeroblob("+strconv.Itoa(hardening.MaxValue+1024)+")"); err == nil {
		return fmt.Errorf("route %s admitted value exceeding SQLITE_LIMIT_LENGTH", live.Route)
	}
	return nil
}

// CheckPragmas verifies connection-level PRAGMA hardening on c.
func CheckPragmas(ctx context.Context, c *sql.Conn) error {
	var trusted int
	if err := c.QueryRowContext(ctx, "PRAGMA trusted_schema").Scan(&trusted); err != nil {
		return fmt.Errorf("read PRAGMA trusted_schema: %w", err)
	}
	if trusted != 0 {
		return fmt.Errorf("PRAGMA trusted_schema = %d, want 0 (OFF)", trusted)
	}
	var tempStore int
	if err := c.QueryRowContext(ctx, "PRAGMA temp_store").Scan(&tempStore); err != nil {
		return fmt.Errorf("read PRAGMA temp_store: %w", err)
	}
	if tempStore != 2 {
		return fmt.Errorf("PRAGMA temp_store = %d, want 2 (MEMORY)", tempStore)
	}
	return nil
}

// CheckFunctionClosure verifies driver function inventory closure, confirms
// approved functions succeed through live.Eval, and confirms refused functions
// fail with a typed admission refusal.
func CheckFunctionClosure(ctx context.Context, live *LiveConnection) error {
	rows, err := live.RawConn.QueryContext(ctx, "SELECT DISTINCT lower(name) FROM pragma_function_list")
	if err != nil {
		return fmt.Errorf("query pragma_function_list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	driverFuncs := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		driverFuncs[name] = true
		switch hardening.FunctionDecision(name) {
		case hardening.DecisionApproved, hardening.DecisionDDLOnly, hardening.DecisionRefused:
		default:
			return fmt.Errorf("unclassified driver function %q", name)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(driverFuncs) == 0 {
		return errors.New("pragma_function_list returned no functions")
	}
	for _, fn := range hardening.Policy().ApprovedFunctions {
		if !driverFuncs[fn] {
			return fmt.Errorf("approved function %q absent from pragma_function_list", fn)
		}
	}
	if _, err := live.Eval(ctx, "SELECT abs(-1), lower('A'), json_valid('{}')"); err != nil {
		return fmt.Errorf("route %s rejected approved functions: %w", live.Route, err)
	}
	for _, probe := range []struct{ name, sql string }{
		{"load_extension", "SELECT load_extension('x')"},
		{"random", "SELECT random()"},
		{"randomblob", "SELECT randomblob(4)"},
		{"sqlite_compileoption_get", "SELECT sqlite_compileoption_get(0)"},
		{"sqlite_source_id", "SELECT sqlite_source_id()"},
		{"unlikely", "SELECT unlikely(1)"},
	} {
		if hardening.FunctionDecision(probe.name) != hardening.DecisionRefused {
			return fmt.Errorf("expected %q to be classified refused", probe.name)
		}
		_, err := live.Eval(ctx, probe.sql)
		if err == nil {
			return fmt.Errorf("route %s admitted refused function %q", live.Route, probe.name)
		}
		if err := live.VerifyAdmission(err); err != nil {
			return fmt.Errorf("route %s refused function %q wrong error kind: %w", live.Route, probe.name, err)
		}
	}
	return nil
}

// CheckModuleClosure verifies that the approved modules are the ones the
// connection registers, that no other can be read, and that virtual table
// creation fails with a typed admission refusal.
func CheckModuleClosure(ctx context.Context, live *LiveConnection) error {
	// SQLite registers its JSON tables when a statement first names one.
	if _, err := live.Eval(ctx, "SELECT 1 FROM json_each('[]'), json_tree('[]')"); err != nil {
		return fmt.Errorf("read JSON tables: %w", err)
	}
	rows, err := live.RawConn.QueryContext(ctx, "SELECT DISTINCT lower(name) FROM pragma_module_list")
	if err != nil {
		return fmt.Errorf("query pragma_module_list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var approved, refused []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if ModuleDecision(name) == hardening.DecisionApproved {
			approved = append(approved, name)
		} else {
			refused = append(refused, name)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, name := range hardening.Policy().ApprovedModules {
		if !slices.Contains(approved, name) {
			return fmt.Errorf("route %s approves module %q, which no connection registers", live.Route, name)
		}
	}
	for _, name := range refused {
		_, err := live.Eval(ctx, `SELECT 1 FROM "`+name+`" LIMIT 1`)
		if err == nil {
			return fmt.Errorf("route %s read module %q, which is not approved", live.Route, name)
		}
		if err := live.VerifyMissing(err); err != nil {
			return fmt.Errorf("route %s module %q wrong error kind: %w", live.Route, name, err)
		}
	}
	_, err = live.Eval(ctx, "CREATE VIRTUAL TABLE temp.bad_vtab USING fts5(x)")
	if err == nil {
		return fmt.Errorf("route %s admitted CREATE VIRTUAL TABLE", live.Route)
	}
	if err := live.VerifyAdmission(err); err != nil {
		return fmt.Errorf("route %s CREATE VIRTUAL TABLE wrong error kind: %w", live.Route, err)
	}
	return nil
}

// CheckInternalTablesUnreachable verifies that every table enumerated from the
// actual initialized internal store is unreachable through live.Eval with a
// typed missing/unknown-object refusal.
func CheckInternalTablesUnreachable(ctx context.Context, live *LiveConnection, tables []string) error {
	if len(tables) == 0 {
		return errors.New("internal table list is empty")
	}
	for _, table := range tables {
		for _, stmt := range []string{
			"SELECT 1 FROM " + table + " LIMIT 1",
			"SELECT 1 FROM main." + table + " LIMIT 1",
		} {
			_, err := live.Eval(ctx, stmt)
			if err == nil {
				return fmt.Errorf("route %s reached internal table via %q", live.Route, stmt)
			}
			// A relation may share a table's name. It answers through its reader,
			// and these connections bind none.
			if _, relation := recordrelations.Lookup(table); relation && errors.Is(err, recordrelations.ErrNoReader) {
				continue
			}
			if err := live.VerifyMissing(err); err != nil {
				return fmt.Errorf("route %s internal table %q wrong error kind: %w", live.Route, table, err)
			}
		}
	}
	return nil
}

// VerifyRoute opens route's live managed connection and verifies every F1 and F2
// hardening check against it, with known-good queries before and after denials.
func VerifyRoute(ctx context.Context, route Route, internalTables []string, probeDir string) error {
	live, err := route.Open(ctx)
	if err != nil {
		return fmt.Errorf("open route %s: %w", route.ID, err)
	}
	if live == nil || live.RawConn == nil || live.Eval == nil || live.Close == nil ||
		live.VerifyAdmission == nil || live.VerifyFileRefusal == nil || live.VerifyMissing == nil {
		return fmt.Errorf("route %s returned incomplete LiveConnection", route.ID)
	}
	defer func() { _ = live.Close() }()
	if err := CheckKnownGood(ctx, live, "before"); err != nil {
		return err
	}
	if err := CheckLimits(live.RawConn); err != nil {
		return fmt.Errorf("route %s limits: %w", route.ID, err)
	}
	if err := CheckPragmas(ctx, live.RawConn); err != nil {
		return fmt.Errorf("route %s pragmas: %w", route.ID, err)
	}
	if err := CheckFunctionClosure(ctx, live); err != nil {
		return fmt.Errorf("route %s functions: %w", route.ID, err)
	}
	if err := CheckModuleClosure(ctx, live); err != nil {
		return fmt.Errorf("route %s modules: %w", route.ID, err)
	}
	if err := CheckFileAccessRefused(ctx, live, probeDir); err != nil {
		return fmt.Errorf("route %s file access: %w", route.ID, err)
	}
	if err := CheckLimitBoundaries(ctx, live); err != nil {
		return fmt.Errorf("route %s limit boundaries: %w", route.ID, err)
	}
	if err := CheckInternalTablesUnreachable(ctx, live, internalTables); err != nil {
		return fmt.Errorf("route %s internal tables: %w", route.ID, err)
	}
	return CheckKnownGood(ctx, live, "after")
}
