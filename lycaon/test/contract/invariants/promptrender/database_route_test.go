package promptrender

import (
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
	_ "modernc.org/sqlite"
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
	contractcheck.FailErr(t, "runPlanOAR failed", runPlanOAR(ctx, stock, h, append(transitions, boundaries...), &summary))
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

	db, err := sql.Open("sqlite", ":memory:")
	contractcheck.FailErr(t, "open reference database", err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(ctx, schema.Reference())
	contractcheck.FailErr(t, "apply reference schema", err)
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
