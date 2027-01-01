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

// UnmatchedEditState is what is known of the files in which an edit found no
// match.
type UnmatchedEditState struct {
	Name  string
	files []unmatchedFile
}

// unmatchedFile names the facts that hold for one file.
type unmatchedFile struct {
	standing  []string
	extent    string
	rewritten bool
}

// UnmatchedEditStates crosses how a file stands to the last reading, what was
// searched of it and whether the edit changed it all the same.
var UnmatchedEditStates = unmatchedEditStates()

func unmatchedEditStates() []UnmatchedEditState {
	standings := []struct {
		name  string
		facts []string
	}{
		{"not_read", []string{"read_not_recorded"}},
		{"unchanged", []string{"unchanged_since_read"}},
		{"changed", []string{"changed_since_read"}},
		{"by_person", []string{"changed_since_read", "changed_by_person"}},
		{"by_agents", []string{"changed_since_read", "changed_by_agents", "changing_agents"}},
		{"by_self", []string{"changed_since_read", "changed_by_self"}},
		{"by_programs", []string{"changed_since_read", "changed_by_programs"}},
		{"by_all", []string{"changed_since_read", "changed_by_person", "changed_by_agents", "changing_agents", "changed_by_self", "changed_by_programs"}},
	}
	extents := []string{"searched_all", "searched_part", "searched_reworked_text"}
	var states []UnmatchedEditState
	for _, standing := range standings {
		for _, extent := range extents {
			for _, rewritten := range []bool{false, true} {
				name := standing.name + "/" + extent
				if rewritten {
					name += "/changed_by_this_edit"
				}
				states = append(states, UnmatchedEditState{name, []unmatchedFile{{standing.facts, extent, rewritten}}})
			}
		}
	}
	every := UnmatchedEditState{Name: "every_state"}
	for i, extent := range extents {
		every.files = append(every.files, unmatchedFile{standings[i].facts, extent, i == 2})
	}
	return append(states, every)
}

// Refusable reports whether a refused edit of one file can find the state: it
// writes nothing and does not change text before it searches.
func (s UnmatchedEditState) Refusable() bool {
	return len(s.files) == 1 && !s.files[0].rewritten && s.files[0].extent != "searched_reworked_text"
}

// Paths are the files of the state.
func (s UnmatchedEditState) Paths() []string {
	return []string{"src/main.go", "src/b.go", "src/c.go"}[:len(s.files)]
}

// Facts returns the state's details.
func (s UnmatchedEditState) Facts() map[string]any {
	facts := map[string]any{}
	add := func(name, value string) {
		values, _ := facts[name].([]string)
		facts[name] = append(values, value)
	}
	for i, path := range s.Paths() {
		file := s.files[i]
		for _, name := range file.standing {
			if name == "changing_agents" {
				add(name, "parser-fix")
				continue
			}
			add(name, path)
		}
		add(file.extent, path)
		if file.rewritten {
			add("changed_by_this_edit", path)
		} else if file.extent == "searched_all" && slices.Contains(file.standing, "unchanged_since_read") {
			add("searched_text_differs", path)
		}
	}
	return facts
}

// runUnmatchedEdits raises what a command's edits report after it returned.
func (h *Harness) runUnmatchedEdits(ctx context.Context, sess *api.Session, cell AuthCell, emit func(FiredOutcome)) {
	offered := slices.Contains(cell.Auth.Offered, "command")
	if !offered && !cell.IsBoundary {
		return
	}
	for _, state := range UnmatchedEditStates {
		_ = h.takeAdvisories()
		_, _ = h.Policy.AfterTool(ctx, sess, "command", nil, "ok", 1, guidance.ToolResultFacts{}.WithFeedback(policycode.EditDidNotMatch, state.Facts(), nil))
		h.EvalCount++
		h.drainAdvisoriesTo(emit, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/%s:%s", policycode.EditDidNotMatch, state.Name), cell, offered)
	}
}
