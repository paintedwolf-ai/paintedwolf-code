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

// refusedWriteTools are the tools whose calls write files under the syntax check.
var refusedWriteTools = []string{"command", "python"}

// syntaxRefusalDomain holds why the syntax check can refuse a write.
var syntaxRefusalDomain = []struct {
	name  string
	code  policycode.Code
	facts map[string]any
}{
	{"broken", policycode.MutationBrokeParse, map[string]any{"parse_syntax_error": true}},
	{"not_improved", policycode.MutationRepairNotImproved, map[string]any{"parse_syntax_error": true}},
	{"timed_out", policycode.MutationParseIncomplete, map[string]any{"parse_timed_out": true}},
	{"canceled", policycode.MutationParseIncomplete, map[string]any{"parse_canceled": true}},
	{"resource_limit", policycode.MutationParseIncomplete, nil},
	{"configuration", policycode.MutationParseFailed, nil},
}

// sweepSyntaxRefusals crosses every reason of the syntax check with new and
// existing files, for each tool on each distinct surface that offers it.
func sweepSyntaxRefusals(ctx context.Context, harness *oarproducers.Harness, cells []oarproducers.AuthCell, check refusalCheck) error {
	for _, tool := range refusedWriteTools {
		surfaces := writerCells(cells, tool)
		if len(surfaces) == 0 {
			return fmt.Errorf("no surface offers %s to refuse its writes", tool)
		}
		for _, cell := range surfaces {
			for _, state := range syntaxRefusalDomain {
				for _, newPath := range []bool{false, true} {
					data := map[string]any{
						"tool": tool, "path": "src/main.go", "mutation_new_path": newPath,
						"parse_language": "go", "parse_phase": "candidate",
						"parse_syntax_error": false, "parse_timed_out": false, "parse_canceled": false,
						"parse_error": "line 3: missing )", "parse_failure": "go parsing stopped",
					}
					maps.Copy(data, state.facts)
					obs := harness.ObserveRejectedTool(ctx, cell, tool, writeArgs(tool), &toolrejection.ToolReject{Code: state.code, Data: data})
					check(fmt.Sprintf("oar/%s:%s:new=%t:tool=%s (%s)", state.code, state.name, newPath, tool, cell.Label), cell, obs, data)
				}
			}
		}
	}
	return nil
}

// sweepUnmatchedEdits crosses the states of an unmatched file for a refused
// edit, on each distinct surface that can make one.
func sweepUnmatchedEdits(ctx context.Context, harness *oarproducers.Harness, cells []oarproducers.AuthCell, check refusalCheck) error {
	surfaces := writerCells(cells, "command")
	if len(surfaces) == 0 {
		return fmt.Errorf("no surface offers command to miss its text")
	}
	for _, cell := range surfaces {
		for _, state := range oarproducers.UnmatchedEditStates {
			if state.Files != 1 {
				continue // A refused edit searches one file.
			}
			data := state.Facts()
			data["path"], data["total_lines"] = "src/main.go", 12
			obs := harness.ObserveRejectedTool(ctx, cell, "command", writeArgs("command"), &toolrejection.ToolReject{Code: policycode.EditOldStringNotFound, Data: data})
			check(fmt.Sprintf("oar/%s:%s (%s)", policycode.EditOldStringNotFound, state.Name, cell.Label), cell, obs, data)
		}
	}
	return nil
}

func writeArgs(tool string) map[string]any {
	if tool == "python" {
		return map[string]any{"code": "open('src/main.go', 'w').write(source)"}
	}
	return map[string]any{"command": "sed -i s/old/new/ src/main.go"}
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
