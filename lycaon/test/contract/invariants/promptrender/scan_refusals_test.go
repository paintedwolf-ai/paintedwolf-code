package promptrender

import (
	"fmt"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// refusalCells gives one recipient for each combination of the calls that can
// raise a refusal. The full sweep owns every state.
func refusalCells(t *testing.T, tools ...string) (*Stock, *oarproducers.Harness, []oarproducers.AuthCell) {
	t.Helper()
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	workers, err := hoststate.WorkerStates(ctx)
	contractcheck.FailErr(t, "load worker states", err)
	all, err := buildOARAuthorityCells(ctx, stock, coordinators, workers)
	contractcheck.FailErr(t, "build authority cells", err)
	h, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build harness", err)
	seen := map[string]bool{}
	var cells []oarproducers.AuthCell
	for _, cell := range all {
		key := fmt.Sprint(cell.Role, cell.Mode)
		for _, tool := range tools {
			key += fmt.Sprint("/", cell.Reach.Status(tool))
		}
		if !seen[key] {
			seen[key] = true
			cells = append(cells, cell)
		}
	}
	return stock, h, cells
}

func TestScanRefusalsFollowTheWayThatWasCalled(t *testing.T) {
	stock, h, cells := refusalCells(t, "command", "scan_compare", "scan_pack", "scan_query", "scan_summary", "scan_list")
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver scan refusals", runScanRefusals(t.Context(), stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}

func TestPathRefusalsNameThePlaceAndAReachableStep(t *testing.T) {
	stock, h, cells := refusalCells(t, "command", "view_image", "scan_pack")
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver path refusals", runPathRefusals(t.Context(), stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}

func TestWatchRefusalsSayWhatHappened(t *testing.T) {
	stock, h, cells := refusalCells(t, "command")
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver watch refusals", runWatchRefusals(t.Context(), stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}
