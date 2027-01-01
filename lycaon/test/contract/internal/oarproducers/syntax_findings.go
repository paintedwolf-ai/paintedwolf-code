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

// SyntaxFindingState is what the syntax check says of the files of one call.
type SyntaxFindingState struct {
	Name  string
	Facts map[string]any
	// Named are the texts that the result has to show.
	Named []string
}

// SyntaxFindingTools are the calls that leave changed files.
var SyntaxFindingTools = []string{"command", "python", "restore_version", "promote_overlay"}

// SyntaxFindingStates crosses the age of the faults, what the check expected,
// how many files have them and whether all are named, and the reasons why a file
// was not checked, alone and beside a file with faults.
var SyntaxFindingStates = syntaxFindingStates()

func syntaxFindingStates() []SyntaxFindingState {
	var states []SyntaxFindingState
	add := func(name string, facts map[string]any) {
		state := SyntaxFindingState{Name: name, Facts: facts}
		for _, value := range facts {
			if values, ok := value.([]string); ok {
				state.Named = append(state.Named, values...)
			}
		}
		states = append(states, state)
	}
	place := func(file string, row int) string { return fmt.Sprintf("%s:%d:5 `func main( {`", file, row) }
	ages := [][]string{{"syntax_new"}, {"syntax_earlier"}, {"syntax_age_unknown"}, {"syntax_new", "syntax_earlier"}}
	for _, files := range [][]string{{"src/main.go"}, {"src/main.go", "src/b.go"}} {
		for _, age := range ages {
			for _, expected := range []bool{false, true} {
				for _, more := range []bool{false, true} {
					for _, leftOut := range []int{0, 1, 3} {
						facts := map[string]any{"syntax_found": files}
						for i, name := range age {
							var places []string
							for _, file := range files {
								places = append(places, place(file, 12+i))
							}
							facts[name] = places
						}
						if expected {
							facts["syntax_expected"] = []string{"src/main.go:12:5 `)`"}
						}
						if more {
							facts["syntax_more"] = files[:1]
						}
						if leftOut > 0 {
							facts["syntax_files_left_out"] = leftOut
						}
						add(fmt.Sprintf("files=%d/%v/expected=%t/more=%t/left_out=%d", len(files), age, expected, more, leftOut), facts)
					}
				}
			}
		}
	}
	add("only_left_out", map[string]any{"syntax_files_left_out": 2})
	reasons := []string{"syntax_unchecked_time", "syntax_unchecked_limit", "syntax_unchecked_stopped", "syntax_unchecked_failed"}
	every := map[string]any{}
	for i, reason := range reasons {
		file := fmt.Sprintf("src/large%d.go", i)
		add(reason, map[string]any{reason: []string{file}})
		add(reason+"/beside_new", map[string]any{reason: []string{file}, "syntax_found": []string{"src/main.go"}, "syntax_new": []string{place("src/main.go", 12)}})
		every[reason] = []string{file}
	}
	add("every_reason", every)
	return states
}

// runSyntaxFindings raises what the syntax check found after a call returned.
func (h *Harness) runSyntaxFindings(ctx context.Context, sess *api.Session, cell AuthCell, emit func(FiredOutcome)) {
	for _, tool := range SyntaxFindingTools {
		offered := slices.Contains(cell.Auth.Offered, tool)
		if !offered && !cell.IsBoundary {
			continue
		}
		for _, state := range SyntaxFindingStates {
			_ = h.takeAdvisories()
			_, _ = h.Policy.AfterTool(ctx, sess, tool, nil, "ok", 1, guidance.ToolResultFacts{}.WithFeedback(policycode.SyntaxCheckFindings, state.Facts, nil))
			h.EvalCount++
			h.drainAdvisoriesTo(emit, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/%s:%s:%s", policycode.SyntaxCheckFindings, tool, state.Name), cell, offered)
		}
	}
}
