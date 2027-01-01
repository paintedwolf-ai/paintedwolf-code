package oarproducers

import (
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// LeftOutState is what the path rules kept out of one call's result.
type LeftOutState struct {
	Name string
	Left []guidance.LeftOutPath
	More bool
}

// LeftOutTools are the calls that come to files they do not name.
var LeftOutTools = []string{"command", "python", "capture_page", "measure_page", "page_open", "page_act", "page_close", "page_snapshot"}

// LeftOutStates crosses how many files a rule that denies and one that asks
// kept out, and whether all are named.
var LeftOutStates = leftOutStates()

func leftOutStates() []LeftOutState {
	files := func(count int, folder string, asks bool) []guidance.LeftOutPath {
		var out []guidance.LeftOutPath
		for i := range count {
			out = append(out, guidance.LeftOutPath{Path: fmt.Sprintf("/work/project/%s/part%d.txt", folder, i), Rule: folder, Asks: asks})
		}
		return out
	}
	var states []LeftOutState
	for denied := range 3 {
		for asked := range 3 {
			if denied+asked == 0 {
				continue
			}
			for _, more := range []bool{false, true} {
				states = append(states, LeftOutState{
					Name: fmt.Sprintf("denied=%d/asked=%d/more=%t", denied, asked, more),
					Left: slices.Concat(files(denied, "notes", false), files(asked, "plans", true)), More: more,
				})
			}
		}
	}
	return states
}

// runLeftOutFiles raises what path rules kept out of a call that returned.
func (h *Harness) runLeftOutFiles(ctx context.Context, sess *api.Session, cell AuthCell, out *[]FiredOutcome) {
	for _, tool := range LeftOutTools {
		offered := slices.Contains(cell.Auth.Offered, tool)
		if !offered && !cell.IsBoundary {
			continue
		}
		for _, state := range LeftOutStates {
			_ = h.takeAdvisories()
			facts := guidance.ToolResultFacts{}.WithLeftOut(state.Left...)
			facts.LeftOutMore = state.More
			_, _ = h.Policy.AfterTool(ctx, sess, tool, nil, "ok", 1, facts)
			h.EvalCount++
			h.drainAdvisoriesTo(out, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/%s:%s:%s", policycode.PathRuleLeftOut, tool, state.Name), cell, offered)
		}
	}
}
