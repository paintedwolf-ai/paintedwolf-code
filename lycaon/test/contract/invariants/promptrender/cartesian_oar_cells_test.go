package promptrender

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// TestOARAuthorityCellsCoverUncappedCoordinatorAndWorkerAxes verifies GAP-23:
// buildOARAuthorityCells must not hard-cap coordinator cells at 44, must cover
// RootCount 0/1/2 and non-default approval/MCP/temp/web/external-hidden states,
// and must preserve all worker BranchView values rather than collapsing them.
func TestOARAuthorityCellsCoverUncappedCoordinatorAndWorkerAxes(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	ctx := t.Context()
	s, err := LoadStock(ctx)
	if err != nil {
		t.Fatalf("LoadStock: %v", err)
	}
	coordStates, err := hoststate.CoordinatorStates(ctx)
	if err != nil {
		t.Fatalf("CoordinatorStates: %v", err)
	}
	workerStates, err := hoststate.WorkerStates(ctx)
	if err != nil {
		t.Fatalf("WorkerStates: %v", err)
	}
	cells, err := buildOARAuthorityCells(ctx, s, coordStates, workerStates)
	if err != nil {
		t.Fatalf("buildOARAuthorityCells: %v", err)
	}

	var coordCount, workerCount int
	wantCoordSubstrings := []string{
		"/roots=none/",
		"/roots=single_git/",
		"/roots=dual_git_first/",
		"/app=" + string(gate.PostureLight) + "/",
		"/app=" + string(gate.PostureBalanced) + "/",
		"/app=" + string(gate.PostureStrict) + "/",
		"/mcp=" + string(hoststate.MCPNone),
		"/mcp=" + string(hoststate.MCPReadOnlyHint),
		"/mcp=" + string(hoststate.MCPMutating),
		"/temp=" + string(hoststate.TempNone) + "/",
		"/temp=" + string(hoststate.TempScratchOnly) + "/",
		"/web=false/",
		"/extH=true/",
	}
	seenCoord := make(map[string]bool, len(wantCoordSubstrings))

	wantWorkerSubstrings := []string{
		"/roots=0/",
		"/roots=1/",
		"/roots=2/",
		"/branch=" + string(hoststate.BranchMainGit) + "/",
		"/branch=" + string(hoststate.BranchMainNonGit) + "/",
		"/branch=" + string(hoststate.BranchLinkedWorktreeGit) + "/",
		"/branch=" + string(hoststate.BranchIsolatedWorker) + "/",
		"/app=" + string(gate.PostureLight) + "/",
		"/app=" + string(gate.PostureStrict) + "/",
		"/temp=" + string(hoststate.TempScratchOnly),
		"/web=false/",
		"/extH=true/",
	}
	seenWorker := make(map[string]bool, len(wantWorkerSubstrings))

	for _, c := range cells {
		if c.IsBoundary {
			continue
		}
		switch c.Role {
		case "coordinator":
			coordCount++
			for _, sub := range wantCoordSubstrings {
				if strings.Contains(c.Label, sub) {
					seenCoord[sub] = true
				}
			}
		case "worker":
			workerCount++
			for _, sub := range wantWorkerSubstrings {
				if strings.Contains(c.Label, sub) {
					seenWorker[sub] = true
				}
			}
		}
	}
	t.Logf("OAR authority cells: total=%d coordinator=%d worker=%d", len(cells), coordCount, workerCount)
	if coordCount <= 44 {
		t.Errorf("coordinator OAR cell count=%d; expected >44 after removing legacy hard cap", coordCount)
	}
	for _, sub := range wantCoordSubstrings {
		if !seenCoord[sub] {
			t.Errorf("coordinator OAR cells missing axis witness matching %q", sub)
		}
	}
	for _, sub := range wantWorkerSubstrings {
		if !seenWorker[sub] {
			t.Errorf("worker OAR cells missing axis witness matching %q", sub)
		}
	}
}
