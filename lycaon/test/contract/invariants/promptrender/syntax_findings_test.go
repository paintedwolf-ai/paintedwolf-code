package promptrender

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// The full sweep owns every recipient. This test delivers each state to one
// recipient of each role and set of tools.
func TestSyntaxFindingsNameEveryPlace(t *testing.T) {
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

	states := map[string]oarproducers.SyntaxFindingState{}
	for _, state := range oarproducers.SyntaxFindingStates {
		states[state.Name] = state
	}
	seen := map[string]map[string]bool{}
	outcomes, err := h.RunLifecycleHookProducers(ctx, writerCells(all, "command"))
	contractcheck.FailErr(t, "raise findings", err)
	for _, out := range outcomes {
		_, label, ok := strings.Cut(out.EventLabel, policycode.SyntaxCheckFindings.String()+":")
		if !ok {
			continue
		}
		tool, name, _ := strings.Cut(label, ":")
		if seen[tool] == nil {
			seen[tool] = map[string]bool{}
		}
		seen[tool][name] = true
		for _, text := range states[name].Named {
			if !strings.Contains(out.ActionCopy, text) {
				t.Errorf("%s (%s): the result does not show %q: %s", out.EventLabel, out.Cell.Label, text, out.ActionCopy)
			}
		}
		if viols := checkClaimsOnce(stock, out.EventLabel, out.ActionCopy, out.Cell.Auth, out.Cell.Mode, out.Cell.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, false); len(viols) > 0 {
			t.Errorf("%s (%s): %v", out.EventLabel, out.Cell.Label, viols)
		}
	}
	for _, tool := range oarproducers.SyntaxFindingTools {
		if len(seen[tool]) != len(states) {
			t.Errorf("%s: %d of %d states raised", tool, len(seen[tool]), len(states))
		}
	}
}
