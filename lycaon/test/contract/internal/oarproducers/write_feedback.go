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

// UnmatchedEditState is how a file without the searched text stands to the
// session's last reading of it.
type UnmatchedEditState struct {
	Name string
	// Files is the number of files that the state needs.
	Files int
	facts []string
}

// UnmatchedEditStates holds every state that an edit's answer tells apart.
var UnmatchedEditStates = []UnmatchedEditState{
	{"not_read", 1, []string{"read_not_recorded"}},
	{"unchanged", 1, []string{"unchanged_since_read"}},
	{"changed", 1, []string{"changed_since_read"}},
	{"by_person", 1, []string{"changed_since_read", "changed_by_person"}},
	{"by_agents", 1, []string{"changed_since_read", "changed_by_agents", "changing_agents"}},
	{"by_self", 1, []string{"changed_since_read", "changed_by_self"}},
	{"by_programs", 1, []string{"changed_since_read", "changed_by_programs"}},
	{"by_all", 1, []string{"changed_since_read", "changed_by_person", "changed_by_agents", "changing_agents", "changed_by_self", "changed_by_programs"}},
	{"every_state", 3, []string{"read_not_recorded", "unchanged_since_read", "changed_since_read"}},
}

// Facts returns the state's details.
func (s UnmatchedEditState) Facts() map[string]any {
	paths := []string{"src/main.go", "src/b.go", "src/c.go"}[:s.Files]
	facts := map[string]any{"unmatched_paths": paths}
	for i, name := range s.facts {
		facts[name] = []string{paths[i%s.Files]}
	}
	if slices.Contains(s.facts, "changing_agents") {
		facts["changing_agents"] = []string{"parser-fix"}
	}
	return facts
}

// runUnmatchedEdits raises what a command's edits report after it returned.
func (h *Harness) runUnmatchedEdits(ctx context.Context, sess *api.Session, cell AuthCell, out *[]FiredOutcome) {
	offered := slices.Contains(cell.Auth.Offered, "command")
	if !offered && !cell.IsBoundary {
		return
	}
	for _, state := range UnmatchedEditStates {
		_ = h.takeAdvisories()
		_, _ = h.Policy.AfterTool(ctx, sess, "command", nil, "ok", 1, guidance.ToolResultFacts{}.WithFeedback(policycode.EditDidNotMatch, state.Facts(), nil))
		h.EvalCount++
		h.drainAdvisoriesTo(out, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/%s:%s", policycode.EditDidNotMatch, state.Name), cell, offered)
	}
}
