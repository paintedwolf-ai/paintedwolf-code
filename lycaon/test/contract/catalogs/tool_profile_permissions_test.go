package contract

import (
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// profileRow is what one tool profile grants, keeps eager, keeps deferred and
// denies, and the command effects it allows.
type profileRow struct {
	ID                              string
	Grants, Eager, Deferred, Denied []string
	Effects                         []toolcontract.CommandEffectClass
}

var profileRows = []profileRow{
	{
		ID:       "implement",
		Grants:   []string{"restore_version", "source_history", "command", "scan_list", "scan_summary", "scan_query", "scan_pack", "scan_compare"},
		Eager:    []string{"command", "command_output", "complete_leg", "request_tools", "skills_read", "terminal_open", "terminal_close", "source_history"},
		Deferred: []string{"page_open", "page_act", "page_close", "capture_page", "scan_pack", "secret_generate", "secret_list", "secret_revoke"},
		Denied:   []string{"edit", "replace_lines", "jq_edit", "delegate_start", "state_set", "write", "read", "grep", "find", "list_dir", "jq", "http_request", "handoff_reserve", "handoff_release", "handoff_release_all"},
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
	{
		ID:      "editor_file",
		Grants:  []string{"command", "code_rewrite"},
		Denied:  []string{"task", "web_search", "fetch_url", "terminal_open", "page_open"},
		Effects: []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly, toolcontract.CommandMutation},
	},
	{
		ID:      "web_research",
		Grants:  []string{"web_search", "fetch_url"},
		Denied:  []string{"command", "task", "scan_pack", "secret_list"},
		Effects: []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly, toolcontract.CommandNetworkEgress},
	},
}

func TestToolProfilePermissions(t *testing.T) {
	loaded, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("load tool profiles: %v", err)
	}
	byID := map[string]sandbox.ToolProfile{}
	for _, p := range loaded {
		byID[p.ID] = p
	}
	expected := map[string]bool{}
	for _, row := range profileRows {
		expected[row.ID] = true
		t.Run(row.ID, func(t *testing.T) {
			p, ok := byID[row.ID]
			if !ok {
				t.Fatal("tool profile is not declared")
			}
			for _, tool := range row.Grants {
				if !p.ToolAllowed(tool) {
					t.Errorf("missing grant for %s", tool)
				}
			}
			for _, tool := range row.Eager {
				if !p.ToolAllowed(tool) || !p.ToolSticky(tool) {
					t.Errorf("%s must be allowed and eager", tool)
				}
			}
			for _, tool := range row.Deferred {
				if !p.ToolAllowed(tool) || !p.ToolDeferred(tool) {
					t.Errorf("%s must be allowed and requestable", tool)
				}
			}
			for _, tool := range row.Denied {
				if p.ToolAllowed(tool) {
					t.Errorf("%s must be denied", tool)
				}
			}
			if p.ToolAllowed("command_stop") {
				t.Error("retired stop offered directly")
			}
			control, err := toolcontract.NewCommandTokens(toolcontract.TokenSessionProcessControl)
			contractcheck.FailErr(t, "toolcontract.NewCommandTokens failed", err)
			if p.CommandEffects.Allows(control) != p.ToolAllowed("command") {
				t.Errorf("job control does not match command access for %s", row.ID)
			}
			if row.Effects != nil {
				want, err := toolcontract.NewCommandEffects(row.Effects...)
				if err != nil {
					t.Fatalf("build expected command effects: %v", err)
				}
				if p.ToolAllowed("command") {
					want |= control
				}
				if p.CommandEffects != want {
					t.Errorf("command effects %v, want %v", p.CommandEffects.Classes(), want.Classes())
				}
			}
		})
	}
	for id := range byID {
		if !expected[id] {
			t.Errorf("tool profile %s has no expected permissions", id)
		}
	}
}
