package promptrender

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

type refusalCheck func(label string, cell oarproducers.AuthCell, obs oarproducers.DeliveredRefusalObservation, data map[string]any)

// sweepUnmatchedEdits crosses the states of an unmatched file for a refused
// edit, on each distinct surface that can make one.
func sweepUnmatchedEdits(ctx context.Context, harness *oarproducers.Harness, cells []oarproducers.AuthCell, check refusalCheck) error {
	surfaces := writerCells(cells, "command")
	if len(surfaces) == 0 {
		return fmt.Errorf("no surface offers command to miss its text")
	}
	for _, cell := range surfaces {
		for _, state := range oarproducers.UnmatchedEditStates {
			if !state.Refusable() {
				continue
			}
			data := state.Facts()
			data["path"], data["total_lines"] = "src/main.go", 12
			obs := harness.ObserveRejectedTool(ctx, cell, "command", map[string]any{"command": "sed -i s/old/new/ src/main.go"}, &toolrejection.ToolReject{Code: policycode.EditOldStringNotFound, Data: data})
			check(fmt.Sprintf("oar/%s:%s (%s)", policycode.EditOldStringNotFound, state.Name, cell.Label), cell, obs, data)
		}
	}
	return nil
}

// sweepUnreadChanges crosses the states of a command that is stopped before it
// takes an unread change away.
func sweepUnreadChanges(ctx context.Context, harness *oarproducers.Harness, cells []oarproducers.AuthCell, check refusalCheck) error {
	surfaces := writerCells(cells, "command")
	if len(surfaces) == 0 {
		return fmt.Errorf("no surface offers command to take a change away")
	}
	for _, cell := range surfaces {
		for _, state := range oarproducers.UnreadChangeStops {
			obs := harness.ObserveRejectedTool(ctx, cell, "command", map[string]any{"command": "cp src/new.go src/main.go"},
				&toolrejection.ToolReject{Code: policycode.FileChangeNotRead, Data: maps.Clone(state.Facts)})
			check(fmt.Sprintf("oar/%s:%s (%s)", policycode.FileChangeNotRead, state.Name, cell.Label), cell, obs, state.Facts)
		}
	}
	return nil
}

// writerCells keeps one cell of each role and set of offered tools with the tool.
func writerCells(cells []oarproducers.AuthCell, tool string) []oarproducers.AuthCell {
	var out []oarproducers.AuthCell
	seen := map[string]bool{}
	for _, cell := range cells {
		if cell.IsBoundary || !slices.Contains(cell.Auth.Offered, tool) {
			continue
		}
		offered := slices.Clone(cell.Auth.Offered)
		slices.Sort(offered)
		key := fmt.Sprint(cell.Role, offered)
		if !seen[key] {
			seen[key] = true
			out = append(out, cell)
		}
	}
	return out
}
