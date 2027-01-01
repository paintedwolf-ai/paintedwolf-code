package contract

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/pongoplain"
)

// The nl branch is token-anchored so it matches the `nl_` prefix and not the
// letters inside ordinary words (inline, only, channel).
var bannedCoordinatorGateNameRE = regexp.MustCompile(`(?i)(greenfield|dispatch[_-]?hint|user[_-]?intent|(^|[_-])nl([_-]|$)|build[_-]?intent|chat[_-]?approv)`)

// coordinatorOccurrenceGates are values the coordinator render sites supply
// beside the reader facts.
var coordinatorOccurrenceGates = map[string]bool{
	// Round notice measurements come from the host's usage ledger for the round.
	"tokens":              true,
	"spend_under_cent":    true,
	"estimated_spend_usd": true,
	"latest_message_seq":  true,
	"round_ordinal":       true,
	"workflow_work_id":    true,
	"tools":               true,
	"tools_minutes":       true,
	// Prerequisite-blocked notice names the blocking producer worker when resolved.
	"producer": true,
	// Bounded grounding repair samples carry host-populated sample strings, truthy when non-empty.
	"observed_handles_sample": true,
	"observed_paths_sample":   true,
	// Bounded grounding repair samples carry host-observed omitted counts.
	"observed_handles_omitted": true,
	"observed_paths_omitted":   true,
	"observed_urls_omitted":    true,
	// A citation repair names the first open citation and the first open web link that an
	// observed page can replace, whether an open citation has no observed place to offer,
	// what the last reply changed nothing with, and whether the kept answer is shown in part.
	"citation_directive":   true,
	"link_directive":       true,
	"source_needed":        true,
	"refused_repairs":      true,
	"retained_answer_cut":  true,
	"agent_skills":         true,
	"rating_questions":     true,
	"agent_host_resources": true,
	// Kick counts of results awaiting landing and of partial workers.
	"pending_overlays": true,
	"partial_workers":  true,
	// Ended commands by how they ended, and how many a notice leaves out.
	"commands_interrupted": true,
	"commands_finished":    true,
	"commands_omitted":     true,
	// The worker name a notice reports, empty for a round with no worker.
	"worker": true,
	// Phase-advanced notice facts when advancing into a held phase.
	"advance_held":       true,
	"advance_held_phase": true,
	// The settled round's notice, built from worker records and the job's report.
	"worker_result":          true,
	"decision_pending":       true,
	"progress_closure_armed": true,
	// Worker-finished kick render facts supplied by kick/render.go.
	"can_resume_wait":       true,
	"suppress_group_action": true,
	// Coordinating mode transition/standing facts supplied by turn orientation and prompt assembly.
	"direct_work_returns":    true,
	"product_writes_allowed": true,
	"promoted_paths":         true,
	"drafted_synthesis":      true,
	// JSON projections of typed citation evaluation in guidance.CloseoutRepairHintData.
	"repair_observations":              true,
	"repair_targets":                   true, // citation repair: rejected occurrences by repair ID
	"document_citation_targets":        true, // citation repair: rejected finding where entries
	"resume_work_allowed":              true,
	"offenders_omitted":                true, // report-document repair: guidance.OffenderHintData
	"offending_keys":                   true, // report-document repair: unread key names
	"allowed_top_level_keys":           true, // report-document repair: allowed top-level report fence keys
	"pinned_body_chars":                true, // report-document repair: char count of pinned body
	"retained_document":                true, // report-document repair: guidance.ReportDocumentFence
	"run_report":                       true, // report-document repair: the draft delivers its run's report
	"llm_timeout":                      true,
	"session_command_mutation_capable": true,
	"guidance":                         true,
	"options_criterion":                true,
	"topology_output":                  true,
	"fanout_plan":                      true,
	"gate_obligations":                 true,
	"completed_ago":                    true,
	"primary_changed":                  true,
	"changes":                          true, // projectroot.DiffRoots rows in RootsChangedKickData
	"active_root":                      true, // projectroot.ActiveRoot in RootsChangedKickData
	"session_folder_changed":           true, // session folder change in EnqueueRootsChangedKick
	"label":                            true, // removed folder label in removedFolderVars
	"workers":                          true, // workers ended with a removed folder in removedFolderVars
	"evidence_digest":                  true,
	"command_refusal":                  true,
	"scan_categories":                  true,
	"scan_findings_count":              true,
	"scan_id":                          true,
	"scanner_id":                       true,
	"obligations":                      true,
	"last_worker_decision_request":     true,
	"review_verdict":                   true,
	"spawnable_reviewers":              true,
	"review_followup_attempts":         true,
	"command_external_changed":         true,
	// How a finished scan ended, what it changed against the scan before it, and the scans still running.
	"scan_complete":           true,
	"scan_partial":            true,
	"scan_compared":           true,
	"scan_new_count":          true,
	"scan_new_critical_count": true,
	"scan_resolved_count":     true,
	"scans_running":           true,
	// How many findings of a finished scan each list holds and leaves out, from coordinatorcontrol.
	"introduced_by_edits_count":         true,
	"introduced_by_edits_omitted_count": true,
	"newly_recorded_count":              true,
	"newly_recorded_omitted_count":      true,
	"fixed_by_edits_count":              true,
	"fixed_by_edits_omitted_count":      true,
	"cleared_count":                     true,
	"cleared_omitted_count":             true,
	// The folders after a change of the chat's folders, from prompts.RootsChangedKickData.
	"new_primary":         true,
	"after_count":         true,
	"after_omitted_count": true,
	"changes_omitted":     true,
	// Citation repair, from guidance.CloseoutRepairHintData and the closeout guard.
	"citation_directive":  true,
	"link_directive":      true,
	"source_needed":       true,
	"refused_repairs":     true,
	"retained_answer_cut": true,
	// Workflow and worker standing in a kick, from kick/render.go and kick/options.go.
	"advance_when_gate_met": true,
	"batch_phase":           true,
	"siblings_in_flight":    true,
	"results_pending":       true,
	"in_flight":             true,
	"notice_kind":           true,
	"producer_state":        true,
	// The mode change and the verify command, from prompts.MergeCoordinatorPromptVars.
	"execution_mode_entered": true,
	"execution_mode_left":    true,
	"verify_command":         true,
	// Results a canceled folder removal kept, from removedFolderVars.
	"overlays": true,
	// The loop value of the templates that include coordinator-reach-tool.md.
	"check_in": true,
}

type coordinatorGateSite struct {
	rel  string
	gate string
}

type coordinatorGateScan struct {
	files int
	sites []coordinatorGateSite
}

func scanCoordinatorPongoBooleanGates(catalogRoot string) (coordinatorGateScan, error) {
	var out coordinatorGateScan
	err := filepath.WalkDir(catalogRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(path, ".md") {
			return nil
		}
		base := filepath.Base(path)
		if !strings.HasPrefix(base, "coordinator") && !strings.Contains(path, string(filepath.Separator)+"partials"+string(filepath.Separator)+"coordinator") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(catalogRoot, path)
		if err != nil {
			return err
		}
		out.files++
		gates, err := templateConditionNames(string(raw))
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		for _, gate := range gates {
			out.sites = append(out.sites, coordinatorGateSite{rel: filepath.ToSlash(rel), gate: gate})
		}
		return nil
	})
	return out, err
}

// templateConditionNames returns every name the conditions of a template read
// from its caller, without the names the template binds itself.
func templateConditionNames(source string) ([]string, error) {
	tree, err := pongoplain.ParseTemplateTree(source)
	if err != nil {
		return nil, err
	}
	var names []string
	var walk func([]*pongoplain.TemplateNode, map[string]bool)
	walk = func(nodes []*pongoplain.TemplateNode, bound map[string]bool) {
		for _, node := range nodes {
			for _, branch := range node.Branches {
				for _, name := range branch.Expr.Identifiers() {
					if !bound[gateRoot(name)] && !slices.Contains(names, name) {
						names = append(names, name)
					}
				}
				walk(branch.Body, bound)
			}
			inner := bound
			if node.Kind == pongoplain.NodeFor || node.Kind == pongoplain.NodeWith {
				inner = maps.Clone(bound)
			}
			if node.Kind != pongoplain.NodeInclude {
				for _, binding := range node.Bindings {
					inner[binding.Name] = true
				}
			}
			for _, name := range node.LoopVars {
				inner[name] = true
			}
			walk(node.Body, inner)
			walk(node.EmptyBody, bound)
		}
	}
	walk(tree.Nodes, map[string]bool{"forloop": true})
	return names, nil
}

// gateRoot is the value a dotted name reads from.
func gateRoot(name string) string {
	root, _, _ := strings.Cut(name, ".")
	return root
}

var allowedKickTriggerClasses = map[string]bool{
	"manifest_on_reenter": true,
	"phase_on_enter":      true,
	"tool_rejection":      true,
	"host_api":            true,
	"wait_trigger":        true,
	"observed_history":    true,
	"workflow_event":      true,
	"overlay_state":       true,
}

var forbiddenKickFiresInSubstrings = []string{
	"greenfield", "user message contains", "strings.Contains", "phrase list",
	"chat yes", "lgtm", "nl intent",
}
