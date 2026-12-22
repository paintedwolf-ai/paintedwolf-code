// Code generated from schemas/released-v1.0.2-tool-inventory.json (release v1.0.2); DO NOT EDIT.

package toolcontract

import "slices"

// ReleasedV102Provenance records the pinned git commit and tree from which
// the frozen v1.0.2 shipped tool inventory was generated.
const (
	ReleasedV102Tag    = "v1.0.2"
	ReleasedV102Commit = "b6120abc30359d6ea98b6f32a3d10deed80066be"
	ReleasedV102Tree   = "fc3319a6ca8c1d63be828caaccc678679148d9e5"
)

// releasedV102Tools is the exact frozen tool inventory shipped at v1.0.2.
// Retirements map members of this frozen set and never expand it.
var releasedV102Tools = []string{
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

// ReleasedV102ToolInventory returns a sorted defensive copy of the frozen
// v1.0.2 shipped tool inventory. Neither newly added live contracts nor
// future retirements alter this set.
func ReleasedV102ToolInventory() []string {
	return slices.Clone(releasedV102Tools)
}

// IsReleasedV102Tool reports whether name is a member of the frozen v1.0.2
// shipped tool inventory.
func IsReleasedV102Tool(name string) bool {
	_, ok := slices.BinarySearch(releasedV102Tools, name)
	return ok
}
