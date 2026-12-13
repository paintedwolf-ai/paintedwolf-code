package sandbox

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLegacyRecallOverlayCompatibilityTranslation(t *testing.T) {
	scopes := PathScopeRegistry{}
	allLegacyRetired := func(name string) bool {
		_, isLegacy := LegacyRecallReaderView(name)
		return !isLegacy
	}

	t.Run("selector-only reach without generic query or history", func(t *testing.T) {
		raw := []byte(`
id: legacy_scan_only
tools:
  scan_summary: sticky
`)
		p, err := parseToolProfileWithLiveCheck(raw, scopes, allLegacyRetired)
		testutil.FailErr(t, "parse legacy_scan_only", err)
		if p.ToolAllowed("scan_summary") {
			t.Fatal("retired scan_summary must not remain callable")
		}
		if !p.ToolAllowed("recall") || !p.ToolSticky("recall") {
			t.Fatalf("expected sticky recall entry point, got tools=%v sticky=%v", p.Tools, p.StickyTools)
		}
		if !p.RecallRecordOnlyProjection() || p.RecallGeneralAllowed() {
			t.Fatalf("expected record-only recall projection: recordOnly=%v general=%v",
				p.RecallRecordOnlyProjection(), p.RecallGeneralAllowed())
		}
		if !p.RecallViewAllowed("scan.summary") || p.RecallViewAllowed("scan.findings") {
			t.Fatalf("unexpected view reach: grants=%v denies=%v", p.RecallViewGrants, p.RecallViewDenies)
		}
	})

	t.Run("sibling access with specific view denied", func(t *testing.T) {
		raw := []byte(`
id: legacy_sibling_deny
tools:
  scan_summary: sticky
  scan_query: sticky
  held_result: true
deny_tools:
  - scan_query
`)
		p, err := parseToolProfileWithLiveCheck(raw, scopes, allLegacyRetired)
		testutil.FailErr(t, "parse legacy_sibling_deny", err)
		if p.ToolAllowed("scan_summary") || p.ToolAllowed("scan_query") || p.ToolAllowed("held_result") {
			t.Fatalf("retired names must not remain callable: tools=%v", p.Tools)
		}
		if len(p.DenyTools) != 0 {
			t.Fatalf("retired scan_query should translate out of DenyTools, got %v", p.DenyTools)
		}
		if !p.RecallRecordOnlyProjection() || !p.ToolAllowed("recall") {
			t.Fatalf("expected record-only recall for remaining siblings")
		}
		if !p.RecallViewAllowed("scan.summary") || !p.RecallViewAllowed("held.call") {
			t.Fatalf("sibling views should remain allowed: grants=%v", p.RecallViewGrants)
		}
		if p.RecallViewAllowed("scan.findings") {
			t.Fatal("denied scan_query must deny scan.findings")
		}
	})

	t.Run("last-view removal drops recall entry point", func(t *testing.T) {
		raw := []byte(`
id: legacy_last_view_removed
tools:
  scan_query: sticky
deny_tools:
  - scan_query
`)
		p, err := parseToolProfileWithLiveCheck(raw, scopes, allLegacyRetired)
		testutil.FailErr(t, "parse legacy_last_view_removed", err)
		if p.ToolAllowed("recall") || p.RecallRecordOnlyProjection() || p.RecallViewAllowed("scan.findings") {
			t.Fatalf("last-view removal must drop recall completely: tools=%v grants=%v", p.Tools, p.RecallViewGrants)
		}
	})

	t.Run("whole-successor denial overrides all legacy grants", func(t *testing.T) {
		raw := []byte(`
id: legacy_whole_successor_denied
tools:
  scan_summary: sticky
  source_history: sticky
deny_tools:
  - recall
`)
		p, err := parseToolProfileWithLiveCheck(raw, scopes, allLegacyRetired)
		testutil.FailErr(t, "parse legacy_whole_successor_denied", err)
		if p.ToolAllowed("recall") || p.RecallRecordOnlyProjection() {
			t.Fatalf("whole-successor deny must block recall: tools=%v denies=%v", p.Tools, p.DenyTools)
		}
		if p.RecallViewAllowed("scan.summary") || p.RecallViewAllowed("source.history") {
			t.Fatalf("whole-successor deny must block all translated views: grants=%v", p.RecallViewGrants)
		}
	})

	t.Run("general recall with specific legacy deny preserves general recall", func(t *testing.T) {
		raw := []byte(`
id: general_recall_with_legacy_deny
tools:
  recall: sticky
  source_history: sticky
  held_result: true
deny_tools:
  - held_result
`)
		p, err := parseToolProfileWithLiveCheck(raw, scopes, allLegacyRetired)
		testutil.FailErr(t, "parse general_recall_with_legacy_deny", err)
		if !p.RecallGeneralAllowed() || p.RecallRecordOnlyProjection() {
			t.Fatalf("expected full general recall: general=%v recordOnly=%v",
				p.RecallGeneralAllowed(), p.RecallRecordOnlyProjection())
		}
		if !p.RecallViewAllowed("source.history") || p.RecallViewAllowed("held.call") {
			t.Fatalf("unexpected view policy: grants=%v denies=%v", p.RecallViewGrants, p.RecallViewDenies)
		}
	})
}
