package promptrender

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// The full sweep owns every state. This test refuses each effect to one
// recipient for each combination of the effects its command holds.
func TestCommandEffectRefusalsNameTheEffect(t *testing.T) {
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
		key := fmt.Sprint(cell.Role, cell.Mode, cell.Reach.Status("command"))
		for _, mark := range []string{toolcontract.ReachCommandMutation, toolcontract.ReachCommandExternalExec, toolcontract.ReachCommandNetworkEgress} {
			key += fmt.Sprint("/", cell.Auth.Reader.Held()[mark])
		}
		if !seen[key] {
			seen[key] = true
			cells = append(cells, cell)
		}
	}
	var summary CartesianSummary
	contractcheck.FailErr(t, "refuse command effects", runCommandEffectRefusals(ctx, stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}
