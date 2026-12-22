package toolcontract

import (
	"sort"
)

// releasedV102LiveTools is the exact frozen tool inventory shipped in v1.0.2
// (lycaon-tools.yaml + native-tools.yaml at tag v1.0.2). Wildcard selectors in
// released overlays expand strictly against this frozen inventory plus retired
// tool declarations so adding new preview tools never alters released globs.
var releasedV102LiveTools = []string{
	"ask_user",
	"capture_page",
	"chmod",
	"chown",
	"code_rewrite",
	"complete_leg",
	"copy",
	"delegate_decompose",
	"delegate_dispatch",
	"delegate_init",
	"delegate_status",
	"delete",
	"diff",
	"edit",
	"extract_archive",
	"fanout_plan",
	"find",
	"git_blame",
	"git_branches",
	"git_checkout",
	"git_commit",
	"git_compare",
	"git_diff",
	"git_log",
	"git_merge",
	"git_ref",
	"git_restore",
	"git_show",
	"git_stash",
	"git_stash_list",
	"git_status",
	"grep",
	"handoff_health",
	"handoff_init",
	"handoff_release",
	"handoff_release_all",
	"handoff_reserve",
	"http_request",
	"jq",
	"jq_edit",
	"list_dir",
	"measure_page",
	"mkdir",
	"move",
	"pack_board",
	"page_act",
	"page_close",
	"page_open",
	"page_snapshot",
	"parse_decomposition",
	"parse_delegation_plan",
	"parse_evaluation",
	"parse_extract_json",
	"parse_validate",
	"plan_append_review_evidence",
	"process_list",
	"process_signal",
	"read",
	"recall",
	"record_finding",
	"render_view",
	"replace_lines",
	"request_budget",
	"request_decision",
	"request_tools",
	"restore_version",
	"scan_compare",
	"scan_list",
	"scan_pack",
	"scan_query",
	"scan_summary",
	"secret_generate",
	"secret_list",
	"secret_revoke",
	"skills_read",
	"source_history",
	"stat",
	"state_close",
	"state_query",
	"state_start",
	"state_update",
	"submit_verdict",
	"summarize",
	"surface_note",
	"survey_repo",
	"terminal_close",
	"terminal_open",
	"terminal_read",
	"terminal_send",
	"terminal_snapshot",
	"verify",
	"view_image",
	"view_video",
	"wc",
	"workflow_advance",
	"workflow_catalog_summaries",
	"workflow_compose",
	"workflow_compose_from_template",
	"workflow_persist",
	"workflow_user_feedback",
	"write",
}

// ReleasedV102ToolInventory returns a sorted defensive copy of the v1.0.2
// shipped tool inventory combined with compiled retirement declarations. It
// intentionally excludes newly added live/preview contracts.
func ReleasedV102ToolInventory() []string {
	seen := make(map[string]bool, len(releasedV102LiveTools)+len(compiledRetirements))
	out := make([]string, 0, len(releasedV102LiveTools)+len(compiledRetirements))
	for _, name := range releasedV102LiveTools {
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
