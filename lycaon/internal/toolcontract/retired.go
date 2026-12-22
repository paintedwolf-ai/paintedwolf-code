package toolcontract

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// MarkdownNoteContract is the content contract for user-facing text a model
// publishes in place of a call.
const MarkdownNoteContract = "paintedwolf.markdown_note"

// Retirement is the successor schemas/agent-public-retirements.json records for
// a retired tool: tool names, typed permission successor operations, or a
// content contract when no call replaces it.
type Retirement struct {
	Successors           []string
	PermissionOperations []string
	ContentContract      string
}

// ShippedToolInventory returns the sorted union of every live and retired
// shipped tool name, used when expanding released selectors (including globs)
// at profile/overlay load time.
func ShippedToolInventory() []string {
	seen := make(map[string]bool, len(compiledContracts)+len(compiledRetirements))
	out := make([]string, 0, len(compiledContracts)+len(compiledRetirements))
	for name := range compiledContracts {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for name := range compiledRetirements {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// recordWritePermissionSuccessors maps released/retiring record-write tools to
// their typed catalog operation IDs (architecture section 2). The public
// successor "command" alone conveys no record-write authority.
var recordWritePermissionSuccessors = map[string][]string{
	"handoff_reserve":                {"path_reservations.reserve"},
	"handoff_release":                {"path_reservations.release"},
	"handoff_release_all":            {"path_reservations.release"},
	"complete_leg":                   {"deliveries.insert"},
	"record_finding":                 {"shared_findings.insert"},
	"task":                           {"workers.start"},
	"worker_cancel":                  {"workers.stop"},
	"instruct_worker":                {"instructions.insert"},
	"message_coordinator":            {"notes.insert"},
	"request_decision":               {"decision_requests.insert"},
	"answer_decision":                {"decision_answers.insert"},
	"ask_user":                       {"user_questions.ask", "user_questions.ask_secret"},
	"promote_overlay":                {"landings.insert"},
	"reject_overlay":                 {"rejections.insert"},
	"shelve_overlay":                 {"shelvings.insert"},
	"fanout_plan":                    {"fanout_legs.insert"},
	"workflow_advance":               {"phase_exits.insert"},
	"workflow_transition":            {"phase_exits.insert"},
	"submit_verdict":                 {"verdicts.insert"},
	"workflow_compose":               {"workflow_compositions.insert"},
	"workflow_compose_from_template": {"workflow_compositions.insert"},
	"workflow_persist":               {"workflow_saves.insert"},
	"state_start":                    {"workflow_proposals.insert"},
	"plan_from_blueprint":            {"blueprint_plans.insert"},
	"held_stop":                      {"held_calls.stop"},
}

// PermissionSuccessorOperations returns the typed catalog operation IDs that
// replace toolName's write permission, when toolName is a record-write tool.
func PermissionSuccessorOperations(toolName string) ([]string, bool) {
	ops, ok := recordWritePermissionSuccessors[strings.TrimSpace(toolName)]
	if !ok {
		return nil, false
	}
	return slices.Clone(ops), true
}

// Retired reports the recorded successor of a retired tool name.
func Retired(name string) (Retirement, bool) {
	retirement, ok := compiledRetirements[strings.TrimSpace(name)]
	return retirement, ok
}

// RetiredToolError is an authored reference to a retired tool. Site names where
// the reference was authored; Retirement carries the recorded successor.
type RetiredToolError struct {
	Site       string
	Tool       string
	Retirement Retirement
}

func (e *RetiredToolError) Error() string {
	return fmt.Sprintf("%s names retired tool %q", e.Site, e.Tool)
}

// RetiredUse refuses an authored name that the host retired. A name still live
// as a tool or command operation is not a retired use.
func RetiredUse(site, name string) error {
	name = strings.TrimSpace(name)
	if _, live := Lookup(name); live || IsCommandOperation(name) {
		return nil
	}
	retirement, ok := Retired(name)
	if !ok {
		return nil
	}
	return &RetiredToolError{Site: site, Tool: name, Retirement: retirement}
}

// RetiredToPublishedText reports a retired tool whose job is now text the
// model publishes, as opposed to host-owned content it receives.
func RetiredToPublishedText(name string) bool {
	contract, ok := compiledRetiredToContent[name]
	return ok && contract == MarkdownNoteContract
}
