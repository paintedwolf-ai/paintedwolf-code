package promptrender

import (
	"fmt"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// The full sweep owns every state. This test delivers the scan refusals to one
// recipient for each combination of the calls that can raise them.
func TestScanRefusalsFollowTheWayThatWasCalled(t *testing.T) {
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
		for _, tool := range []string{"command", "scan_compare", "scan_pack", "scan_query", "scan_summary", "scan_list"} {
			key += fmt.Sprint("/", cell.Reach.Status(tool))
		}
		if !seen[key] {
			seen[key] = true
			cells = append(cells, cell)
		}
	}
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver scan refusals", runScanRefusals(ctx, stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}
