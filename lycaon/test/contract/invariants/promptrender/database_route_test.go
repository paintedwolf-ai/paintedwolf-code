package promptrender

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/toolreach"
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
