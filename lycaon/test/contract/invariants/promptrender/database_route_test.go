package promptrender

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"modernc.org/sqlite"
	"modernc.org/sqlite/vtab"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// The full sweep owns every state. This test isolates the distinct recipient
// and permission transitions for focused verification of delivered advice.
func TestDatabaseRouteTransitions(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "LoadStock failed", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "hoststate.CoordinatorStates failed", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "hoststate.WorkerStates failed", err)
	cells, err := buildOARAuthorityCells(ctx, stock, coordinators, workers)
	contractcheck.FailErr(t, "buildOARAuthorityCells failed", err)
	h, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "oarproducers.NewHarness failed", err)
	seen := map[string]bool{}
	cache := hoststate.NewRenderCache()
	var summary CartesianSummary
	var transitions []oarproducers.AuthCell
	var boundaries []oarproducers.AuthCell
	deferred := false
	for _, cell := range cells {
		if cell.IsBoundary {
			boundaries = append(boundaries, cell)
			continue
		}
		if !cell.Auth.Reader.Valid() {
			continue
		}
		key := fmt.Sprintf("%s/%s/%d/%t/%t/%t/%t", cell.Role, cell.Mode, cell.Reach.Status("command"), cell.Reach.AcceptsField("command", "command"), cell.Reach.ProgramMode("sqlite3", "query"), cell.Reach.ProgramMode("sqlite3", "session"), cell.Reach.Status("python") == toolreach.Callable)
		if seen[key] {
			continue
		}
		seen[key] = true
		transitions = append(transitions, cell)
		if cell.Reach.Status("command") == toolreach.Loadable && cell.Reach.AcceptsField("command", "command") && cell.Reach.ProgramMode("sqlite3", "query") {
			deferred = true
		}
		for range 2 {
			if err := checkDatabaseCartesian(ctx, stock.Engine(), key, "frozen", cell.Mode, cell.Auth, cache, &summary); err != nil {
				contractcheck.FailErr(t, "checkDatabaseCartesian failed", err)
			}
		}
	}
	if len(transitions) == 0 || summary.DatabaseReuses == 0 || summary.DatabaseCells != 2*len(transitions)*databaseCellCount() {
		t.Fatal("no recipient transitions or cached claims")
	}
	if !deferred || len(boundaries) == 0 {
		t.Fatal("missing deferred or boundary authority")
	}
	if err := runDatabaseOAR(ctx, stock, h, append(transitions, boundaries...), &summary); err != nil {
		contractcheck.FailErr(t, "runDatabaseOAR failed", err)
	}
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
	t.Logf("%d recipient transitions %d root cells %d cache reuses %d policy evaluations", len(transitions), summary.DatabaseCells, summary.DatabaseReuses, h.EvalCount)
}

func TestRecommendedDatabaseQueriesAgainstSchema(t *testing.T) {
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "LoadStock failed", err)
	queries, err := databaseRecommendations(stock.Catalog)
	contractcheck.FailErr(t, "load recommended queries", err)
	stops, err := databaseStops(queries)
	contractcheck.FailErr(t, "load database stops", err)
	for _, stop := range stops {
		if stop.command != "" && !strings.HasPrefix(stop.command, ".") {
			queries["database stops"] = append(queries["database stops"], stop.command)
		}
	}
	relations, err := recordrelations.Load()
	contractcheck.FailErr(t, "load record relations", err)
	for _, name := range relations.Names() {
		rel, ok := recordrelations.Lookup(string(name))
		if !ok {
			t.Fatalf("record relation %s is not compiled", name)
		}
		if example := rel.Example(); example != "" {
			queries[string(name)] = []string{example}
		}
	}

	db := sql.OpenDB(referenceConnector{&sqlite.Driver{}})
	defer db.Close()
	db.SetMaxOpenConns(1)
	contractcheck.FailErr(t, "apply reference schema", applyReferenceSchema(ctx, db))
	_, err = db.ExecContext(ctx, `INSERT INTO scan_passes(pass_id, started_at, required_roots, state, complete) VALUES
		('a', '2026-01-01', '[]', 'settled', 1),
		('c', '2026-01-02', '[]', 'running', 0),
		('b', '2026-01-02', '[]', 'settled', 1)`)
	contractcheck.FailErr(t, "seed scan passes", err)

	_, err = db.ExecContext(ctx, `INSERT INTO scan_runs(scan_id, scanner, state, coverage_state, fingerprint_scheme, created_at) VALUES
		('old', 'one', 'complete', 'complete', ?1, '2026-01-01'),
		('new', 'two', 'running', 'unavailable', ?1, '2026-01-02')`, api.ScanFingerprintScheme)
	contractcheck.FailErr(t, "seed scan runs", err)

	expected := map[string][][]any{
		extpacks.NextStepsUnitID(policycode.ScanPassNotFound.String()): {{"b", "settled"}, {"c", "running"}, {"a", "settled"}},
		extpacks.NextStepsUnitID(policycode.ScanNotFound.String()):     {{"new", "two", "running"}, {"old", "one", "complete"}},
	}
	results := map[string][][]any{}
	for source, examples := range queries {
		for _, query := range examples {
			if _, seen := results[query]; !seen {
				results[query] = runRecommendedQuery(t, db, source, query)
			}
			if want, ok := expected[source]; ok && !reflect.DeepEqual(results[query], want) {
				t.Errorf("%s: got %v, want %v", source, results[query], want)
			}
		}
	}
	t.Logf("executed %d distinct recommended queries", len(results))
}

// referenceConnector opens the reference database through a driver of its own,
// so that the modules of this test reach no other connection.
type referenceConnector struct{ driver *sqlite.Driver }

func (c referenceConnector) Connect(context.Context) (driver.Conn, error) {
	return c.driver.Open(":memory:")
}
func (c referenceConnector) Driver() driver.Driver { return c.driver }

// argumentRelation is an empty relation that takes arguments. An ordinary table
// has the same columns, but SQLite calls only a virtual table with arguments.
type argumentRelation struct{ declaration string }

func (r argumentRelation) Create(c vtab.Context, _ []string) (vtab.Table, error) {
	return r, c.Declare(r.declaration)
}

func (r argumentRelation) Connect(c vtab.Context, args []string) (vtab.Table, error) {
	return r.Create(c, args)
}
func (argumentRelation) BestIndex(*vtab.IndexInfo) error        { return nil }
func (r argumentRelation) Open() (vtab.Cursor, error)           { return r, nil }
func (argumentRelation) Disconnect() error                      { return nil }
func (argumentRelation) Destroy() error                         { return nil }
func (argumentRelation) Filter(int, string, []vtab.Value) error { return nil }
func (argumentRelation) Next() error                            { return nil }
func (argumentRelation) Eof() bool                              { return true }
func (argumentRelation) Column(int) (vtab.Value, error)         { return nil, nil }
func (argumentRelation) Rowid() (int64, error)                  { return 0, nil }
func (argumentRelation) Close() error                           { return nil }

// applyReferenceSchema creates the reference tables, each one that declares
// arguments as a relation that can be called with them.
func applyReferenceSchema(ctx context.Context, db *sql.DB) error {
	objects, err := schema.Objects()
	if err != nil {
		return err
	}
	objects = slices.DeleteFunc(objects, func(o schema.Object) bool {
		return !slices.ContainsFunc(o.Columns, func(c schema.Column) bool { return c.Hidden })
	})
	// A module reaches only connections opened after it.
	for _, object := range objects {
		if err := vtab.RegisterModule(db, "arguments_"+object.Name, argumentRelation{object.SQL}); err != nil {
			return err
		}
	}
	if _, err := db.ExecContext(ctx, schema.Reference()); err != nil {
		return err
	}
	for _, object := range objects {
		if _, err := db.ExecContext(ctx, "DROP TABLE "+object.Name+"; CREATE VIRTUAL TABLE "+object.Name+" USING arguments_"+object.Name); err != nil {
			return fmt.Errorf("%s: %w", object.Name, err)
		}
	}
	return nil
}

func runRecommendedQuery(t *testing.T, db *sql.DB, source, query string) [][]any {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), query)
	if err != nil {
		t.Errorf("%s: recommended query %q failed against reference schema: %v", source, query, err)
		return nil
	}
	defer rows.Close()
	columns, err := rows.Columns()
	contractcheck.FailErr(t, "read recommended query columns", err)
	var result [][]any
	for rows.Next() {
		values := make([]any, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		contractcheck.FailErr(t, "read recommended query row", rows.Scan(dest...))
		result = append(result, values)
	}
	contractcheck.FailErr(t, "read recommended query results", rows.Err())
	return result
}
