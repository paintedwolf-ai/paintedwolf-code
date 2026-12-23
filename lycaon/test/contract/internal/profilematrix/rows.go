// Package profilematrix records the tools and effects required for each role.
package profilematrix

import "github.com/lycaon/lycaon/internal/toolcontract"

// Row is what one tool profile grants, keeps eager, keeps deferred and
// denies, and the command effects it allows.
type Row struct {
	ID                              string
	Grants, Eager, Deferred, Denied []string
	Effects                         []toolcontract.CommandEffectClass
}

// Rows binds the profile declaration checks and runtime permission tests to the same expectations.
var Rows = []Row{
	{
		ID:       "implement",
		Grants:   []string{"restore_version", "source_history", "command", "scan_list", "scan_summary", "scan_query", "scan_pack", "scan_compare"},
		Eager:    []string{"command", "command_output", "command_stop", "verify", "complete_leg", "request_tools", "skills_read", "terminal_open", "terminal_close", "source_history"},
		Deferred: []string{"page_open", "page_act", "page_close", "capture_page", "scan_pack", "secret_generate", "secret_list", "secret_revoke", "handoff_reserve"},
		Denied:   []string{"edit", "replace_lines", "jq_edit", "delegate_start", "state_set", "write", "read", "grep", "find", "list_dir", "jq", "http_request"},
		Effects:  []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress},
	},
	{
		ID:       "explore_readonly",
		Grants:   []string{"command"},
		Eager:    []string{"command", "record_finding", "complete_leg", "request_tools", "skills_read"},
		Deferred: []string{"page_open", "page_act", "page_close", "capture_page", "scan_query", "source_history"},
		Denied:   []string{"edit", "replace_lines", "code_rewrite", "jq_edit", "write", "git_commit", "secret_generate", "read", "grep", "find", "list_dir", "jq", "git_status", "git_diff", "git_log", "git_show"},
		Effects:  []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly},
	},
	{ID: "coordinator", Grants: []string{"restore_version", "source_history", "command"}},
	{ID: "worker_readonly", Grants: []string{"command"}},
	{ID: "plan_review_readonly", Grants: []string{"command"}},
	{ID: "plan_write_only", Grants: []string{"command"}},
}
