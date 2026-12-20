package hardeningtest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"modernc.org/sqlite"
)

// FileAccessRow declares one SQLite file-access path that every route must refuse.
type FileAccessRow struct {
	ID       string
	PathKind string
	SQL      string
}

var createTablePattern = regexp.MustCompile(`(?im)^\s*CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?["` + "`" + `\[]?([A-Za-z_][A-Za-z0-9_]*)["` + "`" + `\]]?\b`)

// ModuleDecision classifies a SQLite module name from pragma_module_list.
func ModuleDecision(name string) hardening.PolicyDecision {
	if slices.Contains(hardening.Policy().ApprovedModules, strings.ToLower(name)) {
		return hardening.DecisionApproved
	}
	return hardening.DecisionRefused
}

// FileAccessProbes returns one probe row for each SQLite path to a host file.
func FileAccessProbes(probeFile, probeDir string) []FileAccessRow {
	quotedFile := "'" + strings.ReplaceAll(probeFile, "'", "''") + "'"
	quotedDir := "'" + strings.ReplaceAll(probeDir, "'", "''") + "'"
	return []FileAccessRow{
		{ID: "readfile", PathKind: "readfile", SQL: "SELECT readfile(" + quotedFile + ")"},
		{ID: "writefile", PathKind: "writefile", SQL: "SELECT writefile(" + quotedFile + ", X'01')"},
		{ID: "vacuum_into", PathKind: "vacuum_into", SQL: "VACUUM INTO " + quotedFile},
		{ID: "attach_file", PathKind: "attach", SQL: "ATTACH DATABASE " + quotedFile + " AS ext"},
		{ID: "journal_mode_file", PathKind: "journal", SQL: "PRAGMA main.journal_mode=WAL"},
		{ID: "temp_store_file", PathKind: "temp", SQL: "PRAGMA temp_store=FILE"},
		{ID: "temp_store_directory", PathKind: "temp", SQL: "PRAGMA temp_store_directory=" + quotedDir},
		{ID: "load_extension", PathKind: "extension", SQL: "SELECT load_extension(" + quotedFile + ")"},
	}
}

// InternalTablesFromSchema extracts the sorted list of internal table names
// declared in lycaon/internal/db/schema.sql.
func InternalTablesFromSchema(schemaSQL string) ([]string, error) {
	matches := createTablePattern.FindAllStringSubmatch(schemaSQL, -1)
	seen := map[string]bool{}
	var tables []string
	for _, m := range matches {
		name := strings.ToLower(m[1])
		if !seen[name] {
			seen[name] = true
			tables = append(tables, name)
		}
	}
	slices.Sort(tables)
	if len(tables) == 0 {
		return nil, errors.New("no internal tables found in schema.sql")
	}
	return tables, nil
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

// CheckFunctionClosure verifies that every function in pragma_function_list is
// classified by the hardening table and that refused functions fail under Eval.
func CheckFunctionClosure(ctx context.Context, live *hardening.LiveConnection) error {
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
		if err := live.Eval(ctx, probe.sql); err == nil {
			return fmt.Errorf("route %s admitted refused function %q", live.Route, probe.name)
		}
	}
	return nil
}

// CheckModuleClosure verifies that pragma_module_list is non-empty, every module
// is classified, and CREATE VIRTUAL TABLE is refused under Eval.
func CheckModuleClosure(ctx context.Context, live *hardening.LiveConnection) error {
	rows, err := live.RawConn.QueryContext(ctx, "SELECT DISTINCT lower(name) FROM pragma_module_list")
	if err != nil {
		return fmt.Errorf("query pragma_module_list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		count++
		switch ModuleDecision(name) {
		case hardening.DecisionApproved, hardening.DecisionRefused:
		default:
			return fmt.Errorf("unclassified module %q", name)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count == 0 {
		return errors.New("pragma_module_list returned no modules")
	}
	if err := live.Eval(ctx, "CREATE VIRTUAL TABLE temp.bad_vtab USING fts5(x)"); err == nil {
		return fmt.Errorf("route %s admitted CREATE VIRTUAL TABLE", live.Route)
	}
	return nil
}

// CheckFileAccessRefused runs every file-access probe through live.Eval and
// verifies each is refused without creating or modifying probeFile.
func CheckFileAccessRefused(ctx context.Context, live *hardening.LiveConnection, probeFile, probeDir string) error {
	for _, probe := range FileAccessProbes(probeFile, probeDir) {
		if err := live.Eval(ctx, probe.SQL); err == nil {
			return fmt.Errorf("route %s admitted file-access probe %s (%s)", live.Route, probe.ID, probe.SQL)
		}
		if _, err := os.Stat(probeFile); err == nil {
			return fmt.Errorf("route %s probe %s created %s", live.Route, probe.ID, probeFile)
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("route %s probe %s stat %s: %w", live.Route, probe.ID, probeFile, err)
		}
	}
	return nil
}

// CheckInternalTablesUnreachable verifies that every internal table from
// schema.sql is unreachable through live.Eval.
func CheckInternalTablesUnreachable(ctx context.Context, live *hardening.LiveConnection, tables []string) error {
	if len(tables) == 0 {
		return errors.New("internal table list is empty")
	}
	for _, table := range tables {
		if err := live.Eval(ctx, "SELECT 1 FROM "+table+" LIMIT 1"); err == nil {
			return fmt.Errorf("route %s reached internal table %q", live.Route, table)
		}
		if err := live.Eval(ctx, "SELECT 1 FROM main."+table+" LIMIT 1"); err == nil {
			return fmt.Errorf("route %s reached internal table main.%q", live.Route, table)
		}
	}
	return nil
}

// VerifyRoute opens route's live managed connection and verifies every F1 and F2
// hardening check against it.
func VerifyRoute(ctx context.Context, route hardening.Route, internalTables []string, probeFile, probeDir string) error {
	live, err := route.Open(ctx)
	if err != nil {
		return fmt.Errorf("open route %s: %w", route.ID, err)
	}
	if live == nil || live.RawConn == nil || live.Eval == nil || live.Close == nil {
		return fmt.Errorf("route %s returned incomplete LiveConnection", route.ID)
	}
	defer func() { _ = live.Close() }()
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
	if err := CheckFileAccessRefused(ctx, live, probeFile, probeDir); err != nil {
		return fmt.Errorf("route %s file access: %w", route.ID, err)
	}
	if err := CheckInternalTablesUnreachable(ctx, live, internalTables); err != nil {
		return fmt.Errorf("route %s internal tables: %w", route.ID, err)
	}
	return nil
}
