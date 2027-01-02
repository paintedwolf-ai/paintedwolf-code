package promptrender

import (
	"slices"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// The full sweep owns every state. This test delivers the folder refusals alone.
func TestFolderRefusalsNameTheFoldersOfTheCase(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	stock, err := LoadStock(ctx)
	contractcheck.FailErr(t, "load stock", err)
	coordinators, err := hoststate.CoordinatorStates(ctx)
	contractcheck.FailErr(t, "load coordinator states", err)
	cells, err := buildOARAuthorityCells(ctx, stock, coordinators, nil)
	contractcheck.FailErr(t, "build authority cells", err)
	h, err := oarproducers.NewHarness(stock.Catalog, stock.Schemas, stock.Engine())
	contractcheck.FailErr(t, "build harness", err)
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver folder refusals", runFolderRefusals(ctx, stock, h, cells, &summary))
	if violations := slices.Concat(summary.Violations, summary.CoordinatingReadOnlyViolations); len(violations) > 0 {
		t.Fatal(violations)
	}
}
