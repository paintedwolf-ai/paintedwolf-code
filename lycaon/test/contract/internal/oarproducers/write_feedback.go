package oarproducers

import (
	"context"
	"fmt"
	"maps"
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

// runWriteReports raises what a command reports of its writes after it returned.
func (h *Harness) runWriteReports(ctx context.Context, sess *api.Session, cell AuthCell, emit func(FiredOutcome)) {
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
	for _, state := range UnreadChangeReports {
		_ = h.takeAdvisories()
		_, _ = h.Policy.AfterTool(ctx, sess, "command", nil, "ok", 1, guidance.ToolResultFacts{}.WithFeedback(policycode.UnreadChangeReplaced, state.Facts, nil))
		h.EvalCount++
		h.drainAdvisoriesTo(emit, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/%s:%s", policycode.UnreadChangeReplaced, state.Name), cell, offered)
	}
	_ = h.takeAdvisories()
	_, _ = h.Policy.AfterTool(ctx, sess, "command", nil, "ok", 1, guidance.ToolResultFacts{}.WithFeedback(policycode.SaveRemainderLeft, map[string]any{
		"remainder_paths": []string{"src/.paintedwolf-remove-abc123"},
	}, nil))
	h.EvalCount++
	h.drainAdvisoriesTo(emit, oar.AnchorToolPost, fmt.Sprintf("tool.post_invoke/%s:default", policycode.SaveRemainderLeft), cell, offered)
}

// UnreadChangeState is one answer about a change that the session has not read.
type UnreadChangeState struct {
	Name  string
	Path  string
	Facts map[string]any
}

// unreadAuthors are the people and programs that a certain change can name.
type unreadAuthor struct {
	name                   string
	person, agent, outside bool
}

var unreadAuthors = []unreadAuthor{
	{"person", true, false, false}, {"agent", false, true, false}, {"outside", false, false, true},
	{"person_agent", true, true, false}, {"person_outside", true, false, true}, {"agent_outside", false, true, true}, {"all", true, true, true},
}

// UnreadChangeStops are all states of the answer that stops a command before it
// takes such a change away.
var UnreadChangeStops = unreadChangeStops()

func unreadChangeStops() []UnreadChangeState {
	var states []UnreadChangeState
	for _, author := range unreadAuthors {
		for _, removes := range []bool{false, true} {
			for _, onlyRemoves := range []bool{false, true} {
				for _, leftOut := range []bool{false, true} {
					for _, others := range []string{"", "other_unread_files", "other_unread_staged"} {
						facts := map[string]any{
							"path": "src/main.go", "file_removal": removes, "change_by_person": author.person, "change_outside": author.outside,
							"change_first_line": 3, "change_last_line": 4, "change_text": "const limit = 20\nconst step = 5",
							"change_lines_left_out": leftOut, "change_only_removes": onlyRemoves,
						}
						if author.agent {
							facts["changing_agents"] = []string{"parser-fix"}
						}
						if others != "" {
							facts[others] = []string{"src/b.go"}
						}
						states = append(states, UnreadChangeState{
							Name: fmt.Sprintf("%s/removal=%t/only_removes=%t/left_out=%t/others=%s", author.name, removes, onlyRemoves, leftOut, others),
							Path: "src/main.go", Facts: facts,
						})
					}
				}
			}
		}
	}
	return append(states, unreadStagedStops()...)
}

// unreadStagedStops are the states in which the change is staged text. Its
// author can also be missing from the record.
func unreadStagedStops() []UnreadChangeState {
	var states []UnreadChangeState
	for _, author := range append(slices.Clone(unreadAuthors), unreadAuthor{name: "unknown"}) {
		for _, onlyRemoves := range []bool{false, true} {
			for _, leftOut := range []bool{false, true} {
				for _, others := range []string{"", "other_unread_files", "other_unread_staged"} {
					facts := map[string]any{
						"path": "src/main.go", "file_removal": false, "change_staged": true,
						"change_by_person": author.person, "change_outside": author.outside, "change_author_unknown": author.name == "unknown",
						"change_first_line": 3, "change_last_line": 4, "change_text": "const limit = 20\nconst step = 5",
						"change_lines_left_out": leftOut, "change_only_removes": onlyRemoves,
					}
					if author.agent {
						facts["changing_agents"] = []string{"parser-fix"}
					}
					if others != "" {
						facts[others] = []string{"src/b.go"}
					}
					states = append(states, UnreadChangeState{
						Name: fmt.Sprintf("staged/%s/only_removes=%t/left_out=%t/others=%s", author.name, onlyRemoves, leftOut, others),
						Path: "src/main.go", Facts: facts,
					})
				}
			}
		}
	}
	return states
}

// UnreadChangeReports are all states of the answer that names what a command
// took away.
var UnreadChangeReports = unreadChangeReports()

func unreadChangeReports() []UnreadChangeState {
	authors := map[string][]string{
		"person": {"changed_by_person"}, "agent": {"changed_by_agents", "changing_agents"}, "outside": {"changed_outside"},
		"unknown": {"changed_by_unknown"}, "person_unknown": {"changed_by_person", "changed_by_unknown"},
	}
	var states []UnreadChangeState
	for _, author := range slices.Sorted(maps.Keys(authors)) {
		for _, taken := range []string{"unread_replaced", "unread_removed", "unread_saved_during_run"} {
			for _, kept := range []string{"earlier_content", "earlier_content_missing"} {
				facts := map[string]any{taken: []string{"src/main.go"}, kept: []string{"src/main.go"}}
				if kept == "earlier_content" {
					facts[kept] = []string{"/tmp/versions/v1/src/main.go"}
				}
				for _, name := range authors[author] {
					facts[name] = []string{"src/main.go"}
				}
				if author == "agent" {
					facts["changing_agents"] = []string{"parser-fix"}
				}
				states = append(states, UnreadChangeState{Name: author + "/" + taken + "/" + kept, Path: "src/main.go", Facts: facts})
			}
		}
	}
	for _, author := range slices.Sorted(maps.Keys(authors)) {
		for _, taken := range []string{"unread_unstaged", "unread_staged_unknown"} {
			facts := map[string]any{taken: []string{"src/main.go"}, "staged_text_objects": []string{"8baef1b4abc478178b004d62031cf7fe6db6f903"}}
			for _, name := range authors[author] {
				if name == "changed_by_unknown" {
					name = "staged_by_unknown"
				}
				facts[name] = []string{"src/main.go"}
			}
			if author == "agent" {
				facts["changing_agents"] = []string{"parser-fix"}
			}
			states = append(states, UnreadChangeState{Name: author + "/" + taken, Path: "src/main.go", Facts: facts})
		}
	}
	return states
}
