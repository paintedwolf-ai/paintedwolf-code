package promptrender

import (
	"fmt"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

// refusalCells loads one recipient for each combination of the named calls'
// reach and the command forms it admits.
func refusalCells(t *testing.T, tools []string, programs ...[]string) (*Stock, *oarproducers.Harness, []oarproducers.AuthCell) {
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
		for _, words := range programs {
			key += fmt.Sprint("/", cell.Reach.ProgramInvocation(ctx, words...))
		}
		if !seen[key] {
			seen[key] = true
			cells = append(cells, cell)
		}
	}
	return stock, h, cells
}

// The full sweep owns every state. This test delivers the scan refusals to one
// recipient for each way a command reaches it.
func TestScanRefusalsReachTheReader(t *testing.T) {
	stock, h, cells := refusalCells(t, []string{"command"})
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver scan refusals", runScanRefusals(t.Context(), stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}

func TestInterruptedCallsReadAsWhatTheHostKnows(t *testing.T) {
	stock, h, cells := refusalCells(t, []string{"command"})
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver interrupted calls", runInterruptedCalls(t.Context(), stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}

func TestSecretRefusalsNameOnlyFormsTheReaderCanRun(t *testing.T) {
	stock, h, cells := refusalCells(t, []string{"command"},
		[]string{"tee", "FILE"}, []string{"yq", "-i", ".", "FILE"}, []string{"external"})
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver secret refusals", runSecretRefusals(t.Context(), stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}

func TestPathRefusalsNameThePlaceAndAReachableStep(t *testing.T) {
	stock, h, cells := refusalCells(t, []string{"command", "view_image"})
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver path refusals", runPathRefusals(t.Context(), stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}

func TestStateRefusalsNameTheirCase(t *testing.T) {
	stock, h, cells := refusalCells(t, []string{"command"})
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver refusals by state", runStateRefusals(t.Context(), stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}

func TestWatchRefusalsSayWhatHappened(t *testing.T) {
	stock, h, cells := refusalCells(t, []string{"command"})
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver watch refusals", runWatchRefusals(t.Context(), stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}

// One recipient for each set of Git commands it can run meets every reason.
func TestGitRefusalsNameTheReasonAndAStep(t *testing.T) {
	stock, h, cells := refusalCells(t, []string{"command"}, []string{"git", "stash", "push"}, []string{"git", "worktree", "add", "../other"}, []string{"git", "status"})
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver Git refusals", runGitRefusals(t.Context(), stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}

func TestRowRefusalsGiveTheFormOfEachColumn(t *testing.T) {
	stock, h, cells := refusalCells(t, []string{"command"})
	var summary CartesianSummary
	contractcheck.FailErr(t, "deliver refused rows", runRowRefusals(t.Context(), stock, h, cells, &summary))
	if len(summary.Violations) > 0 {
		t.Fatal(summary.Violations)
	}
}
