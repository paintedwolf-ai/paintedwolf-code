package toolvocab_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolvocab"
)

// Grants and denies of retired tools are refused with the recorded successor;
// live tools, command operations and patterns are not retired uses.
func TestRetiredNamesRefusesProfileReferences(t *testing.T) {
	live := []sandbox.ToolProfile{{ID: "live", Tools: map[string]bool{"command": true, "state_start": true}, DenyTools: []string{"state_*", "git_commit", "read"}}}
	if err := toolvocab.RetiredNames(live, nil, nil); err != nil {
		t.Fatalf("live names refused: %v", err)
	}
	for _, profile := range []sandbox.ToolProfile{
		{ID: "grants", Tools: map[string]bool{"handoff_health": true}},
		{ID: "denies", DenyTools: []string{"handoff_health"}},
	} {
		var retired *toolcontract.RetiredToolError
		err := toolvocab.RetiredNames([]sandbox.ToolProfile{profile}, nil, nil)
		if !errors.As(err, &retired) || retired.Tool != "handoff_health" ||
			!slices.Equal(retired.Retirement.Successors, []string{"pack_board"}) {
			t.Fatalf("%s: refusal = %v", profile.ID, err)
		}
	}
}

func TestRetiredNamesAllowsTranslatedLegacyRecallOverlayProfiles(t *testing.T) {
	// Profiles parsed through sandbox.ParseToolProfile translate legacy recall/scan
	// reader keys into RecallViewGrants/RecallViewDenies so installed overlays
	// mentioning held_result, source_history, scan_summary, or scan_query pass
	// vocabulary checks without creating callable legacy aliases.
	profileYAML := []byte(`
id: installed_legacy_overlay
tools:
  scan_summary: sticky
  scan_query: sticky
  source_history: true
deny_tools:
  - scan_query
`)
	p, err := sandbox.ParseToolProfile(profileYAML, sandbox.PathScopeRegistry{})
	if err != nil {
		t.Fatalf("ParseToolProfile: %v", err)
	}
	if err := toolvocab.RetiredNames([]sandbox.ToolProfile{p}, nil, nil); err != nil {
		t.Fatalf("RetiredNames refused translated overlay profile: %v", err)
	}
	if !p.RecallViewAllowed("scan.summary") || !p.RecallViewAllowed("source.history") || p.RecallViewAllowed("scan.findings") {
		t.Fatalf("unexpected translated view policy: grants=%v denies=%v", p.RecallViewGrants, p.RecallViewDenies)
	}
}
