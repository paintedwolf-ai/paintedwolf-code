package sandbox

import (
	"context"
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

	t.Run("denied sticky legacy reader does not make surviving deferred grant sticky", func(t *testing.T) {
		raw := []byte(`
id: legacy_sticky_denied_deferred_survives
tools:
  scan_summary: sticky
  scan_query: true
deny_tools:
  - scan_summary
`)
		p, err := parseToolProfileWithLiveCheck(raw, scopes, allLegacyRetired)
		testutil.FailErr(t, "parse legacy_sticky_denied_deferred_survives", err)
		if !p.ToolAllowed("recall") || !p.RecallRecordOnlyProjection() {
			t.Fatalf("expected record-only recall for surviving scan.findings: tools=%v recordOnly=%v",
				p.Tools, p.RecallRecordOnlyProjection())
		}
		if p.ToolSticky("recall") {
			t.Fatal("denied sticky scan_summary must not make surviving deferred scan_query sticky")
		}
		if !p.ToolDeferred("recall") {
			t.Fatal("surviving deferred scan_query must keep recall deferred")
		}
		if !p.ToolSticky("request_tools") {
			t.Fatal("deferred recall entry point must keep request_tools sticky")
		}
		if p.RecallViewAllowed("scan.summary") || !p.RecallViewAllowed("scan.findings") {
			t.Fatalf("unexpected view reach: grants=%v denies=%v", p.RecallViewGrants, p.RecallViewDenies)
		}
	})
}

func TestBoundaryRecallPolicyIsolatesProjectsSharingProfileID(t *testing.T) {
	scopes := PathScopeRegistry{}
	allLegacyRetired := func(name string) bool {
		_, isLegacy := LegacyRecallReaderView(name)
		return !isLegacy
	}
	baseProf, err := parseToolProfileWithLiveCheck([]byte(`
id: worker_readonly
tools:
  read: sticky
`), scopes, allLegacyRetired)
	testutil.FailErr(t, "parse base", err)

	projAProf, err := parseToolProfileWithLiveCheck([]byte(`
id: worker_readonly
tools:
  scan_summary: sticky
`), scopes, allLegacyRetired)
	testutil.FailErr(t, "parse project A", err)

	projBProf, err := parseToolProfileWithLiveCheck([]byte(`
id: worker_readonly
tools:
  recall: sticky
  scan_summary: sticky
  scan_query: sticky
deny_tools:
  - scan_summary
`), scopes, allLegacyRetired)
	testutil.FailErr(t, "parse project B", err)

	projCProf, err := parseToolProfileWithLiveCheck([]byte(`
id: worker_readonly
tools:
  scan_summary: sticky
deny_tools:
  - recall
`), scopes, allLegacyRetired)
	testutil.FailErr(t, "parse project C", err)

	boundary := NewBoundary(Config{}, []ToolProfile{baseProf})
	boundary.SetProfileSource(func(_ context.Context, sessionID string) []ToolProfile {
		switch sessionID {
		case "sess-project-a":
			return []ToolProfile{projAProf}
		case "sess-project-b":
			return []ToolProfile{projBProf}
		case "sess-project-c":
			return []ToolProfile{projCProf}
		default:
			return nil
		}
	})

	ctxA := WithSessionID(context.Background(), "sess-project-a")
	ctxB := WithSessionID(context.Background(), "sess-project-b")
	ctxC := WithSessionID(context.Background(), "sess-project-c")

	if !boundary.RecallRecordOnly(ctxA, "worker_readonly") {
		t.Fatal("project A must resolve record-only recall")
	}
	if boundary.RecallRecordOnly(ctxB, "worker_readonly") {
		t.Fatal("project B must resolve general recall, not record-only")
	}
	if boundary.RecallRecordOnly(ctxC, "worker_readonly") {
		t.Fatal("project C with denied recall must not resolve record-only")
	}

	grantsA, deniesA, recordOnlyA, deniedA := boundary.RecallViewPolicy(ctxA, "worker_readonly")
	if !recordOnlyA || deniedA || !grantsA["scan.summary"] || len(deniesA) != 0 {
		t.Fatalf("unexpected project A policy: grants=%v denies=%v recordOnly=%v denied=%v",
			grantsA, deniesA, recordOnlyA, deniedA)
	}
	grantsB, deniesB, recordOnlyB, deniedB := boundary.RecallViewPolicy(ctxB, "worker_readonly")
	if recordOnlyB || deniedB || !grantsB["scan.findings"] || !deniesB["scan.summary"] {
		t.Fatalf("unexpected project B policy: grants=%v denies=%v recordOnly=%v denied=%v",
			grantsB, deniesB, recordOnlyB, deniedB)
	}
	grantsC, _, recordOnlyC, deniedC := boundary.RecallViewPolicy(ctxC, "worker_readonly")
	if !deniedC || recordOnlyC || len(grantsC) != 0 {
		t.Fatalf("unexpected project C policy: grants=%v recordOnly=%v denied=%v",
			grantsC, recordOnlyC, deniedC)
	}
}

func TestBoundaryRecallRecordOnlyAndViewPolicyParityWithWildcardsAndViews(t *testing.T) {
	cases := []struct {
		name           string
		yaml           string
		wantRecordOnly bool
		wantDenied     bool
		wantGrant      string
		wantDeny       string
	}{
		{
			name:           "view_only_modern_profile",
			yaml:           "id: p\ntools: {}\nrecall_views: [scan.summary]\n",
			wantRecordOnly: true,
			wantGrant:      "scan.summary",
		},
		{
			name:           "wildcard_deny_clears_legacy_and_modern_scan_views",
			yaml:           "id: p\ntools:\n  scan_summary: sticky\nrecall_views: [scan.list]\ndeny_tools: [scan_*]\n",
			wantRecordOnly: false,
			wantDeny:       "scan.summary",
		},
		{
			name:           "whole_successor_deny_overrides_modern_recall_views",
			yaml:           "id: p\ntools: {}\nrecall_views: [scan.summary]\ndeny_tools: [recall]\n",
			wantRecordOnly: false,
			wantDenied:     true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prof, err := ParseToolProfile([]byte(tc.yaml), PathScopeRegistry{})
			if err != nil {
				t.Fatalf("ParseToolProfile: %v", err)
			}
			b := NewBoundary(Config{}, []ToolProfile{prof})
			ctx := context.Background()
			gotRecordOnly := b.RecallRecordOnly(ctx, prof.ID)
			grants, denies, polRecordOnly, polDenied := b.RecallViewPolicy(ctx, prof.ID)
			if gotRecordOnly != polRecordOnly || gotRecordOnly != tc.wantRecordOnly {
				t.Fatalf("RecallRecordOnly=%v RecallViewPolicy.recordOnly=%v want=%v", gotRecordOnly, polRecordOnly, tc.wantRecordOnly)
			}
			if polDenied != tc.wantDenied {
				t.Fatalf("recallDenied=%v want=%v", polDenied, tc.wantDenied)
			}
			if tc.wantGrant != "" && !grants[tc.wantGrant] {
				t.Fatalf("expected grant %q in %v", tc.wantGrant, grants)
			}
			if tc.wantDeny != "" && (!denies[tc.wantDeny] || grants[tc.wantDeny]) {
				t.Fatalf("expected %q denied (grants=%v denies=%v)", tc.wantDeny, grants, denies)
			}
		})
	}
}

func TestExplicitRecallViewsAndShippedProfiles(t *testing.T) {
	scopes := PathScopeRegistry{}

	t.Run("explicit-only recall_views without recall in tools projects record-only", func(t *testing.T) {
		raw := []byte(`
id: explicit_record_only
tools:
  command: sticky
recall_views:
  - source.history
`)
		p, err := ParseToolProfile(raw, scopes)
		testutil.FailErr(t, "parse explicit_record_only", err)
		if !p.ToolAllowed("recall") || !p.ToolSticky("recall") || !p.RecallRecordOnlyProjection() || p.RecallGeneralAllowed() {
			t.Fatalf("expected sticky record-only recall: allowed=%v sticky=%v recordOnly=%v general=%v",
				p.ToolAllowed("recall"), p.ToolSticky("recall"), p.RecallRecordOnlyProjection(), p.RecallGeneralAllowed())
		}
		if !p.RecallViewAllowed("source.history") || p.RecallViewAllowed("worker.history") {
			t.Fatalf("unexpected view reach: grants=%v", p.RecallViewGrants)
		}
	})

	t.Run("explicit deny_recall_views overrides legacy grants", func(t *testing.T) {
		raw := []byte(`
id: explicit_deny_over_legacy
tools:
  source_history: sticky
  held_result: sticky
deny_recall_views:
  - source.history
`)
		p, err := ParseToolProfile(raw, scopes)
		testutil.FailErr(t, "parse explicit_deny_over_legacy", err)
		if p.RecallViewAllowed("source.history") || !p.RecallViewAllowed("held.call") {
			t.Fatalf("expected source.history denied and held.call allowed: grants=%v denies=%v",
				p.RecallViewGrants, p.RecallViewDenies)
		}
		if !p.RecallRecordOnlyProjection() || !p.ToolSticky("recall") {
			t.Fatalf("expected sticky record-only recall for surviving held.call")
		}
	})

	t.Run("legacy wildcard deny overrides explicit recall_views grants", func(t *testing.T) {
		raw := []byte(`
id: wildcard_deny_over_explicit
tools:
  command: sticky
recall_views:
  - source.history
  - worker.history
  - held.call
deny_tools:
  - "source_*"
  - "worker_*"
`)
		p, err := ParseToolProfile(raw, scopes)
		testutil.FailErr(t, "parse wildcard_deny_over_explicit", err)
		if p.RecallViewAllowed("source.history") || p.RecallViewAllowed("worker.history") {
			t.Fatalf("prefix denies source_*/worker_* must deny source.history and worker.history: grants=%v denies=%v",
				p.RecallViewGrants, p.RecallViewDenies)
		}
		if !p.RecallViewAllowed("held.call") || !p.RecallRecordOnlyProjection() {
			t.Fatalf("surviving held.call must remain allowed in record-only mode")
		}
	})

	t.Run("denied sticky explicit view does not make surviving deferred legacy grant sticky", func(t *testing.T) {
		raw := []byte(`
id: explicit_sticky_denied_deferred_survives
tools:
  held_result: true
recall_views:
  - source.history
deny_recall_views:
  - source.history
`)
		p, err := ParseToolProfile(raw, scopes)
		testutil.FailErr(t, "parse explicit_sticky_denied_deferred_survives", err)
		if !p.ToolAllowed("recall") || !p.RecallRecordOnlyProjection() {
			t.Fatalf("expected record-only recall for surviving deferred held.call")
		}
		if p.ToolSticky("recall") || !p.ToolDeferred("recall") || !p.ToolSticky("request_tools") {
			t.Fatalf("denied sticky view must not make surviving deferred grant sticky: sticky=%v deferred=%v reqTools=%v",
				p.ToolSticky("recall"), p.ToolDeferred("recall"), p.ToolSticky("request_tools"))
		}
		if p.RecallViewAllowed("source.history") || !p.RecallViewAllowed("held.call") {
			t.Fatalf("unexpected view reach: grants=%v denies=%v", p.RecallViewGrants, p.RecallViewDenies)
		}
	})

	t.Run("last-view removal via deny_recall_views drops recall completely", func(t *testing.T) {
		raw := []byte(`
id: explicit_last_view_removed
tools:
  command: sticky
recall_views:
  - source.history
deny_recall_views:
  - source.history
`)
		p, err := ParseToolProfile(raw, scopes)
		testutil.FailErr(t, "parse explicit_last_view_removed", err)
		if p.ToolAllowed("recall") || p.ToolSticky("recall") || p.RecallRecordOnlyProjection() || p.RecallGeneralAllowed() {
			t.Fatalf("last-view removal must drop recall completely: tools=%v sticky=%v recordOnly=%v",
				p.Tools, p.StickyTools, p.RecallRecordOnlyProjection())
		}
	})

	t.Run("whole recall denial overrides explicit recall_views", func(t *testing.T) {
		raw := []byte(`
id: whole_recall_deny_over_explicit
tools:
  command: sticky
recall_views:
  - source.history
  - held.call
deny_tools:
  - recall
`)
		p, err := ParseToolProfile(raw, scopes)
		testutil.FailErr(t, "parse whole_recall_deny_over_explicit", err)
		if p.ToolAllowed("recall") || p.RecallRecordOnlyProjection() || p.RecallViewAllowed("source.history") || p.RecallViewAllowed("held.call") {
			t.Fatalf("whole recall deny must block recall and all explicit views")
		}
	})

	t.Run("unregistered-only recall_views fail closed with no recall or stickiness", func(t *testing.T) {
		raw := []byte(`
id: unregistered_views_only
tools:
  command: sticky
recall_views:
  - unknown.view
  - nonexistent.reader
`)
		p, err := ParseToolProfile(raw, scopes)
		testutil.FailErr(t, "parse unregistered_views_only", err)
		if p.ToolAllowed("recall") || p.ToolSticky("recall") || p.ToolDeferred("recall") || p.RecallRecordOnlyProjection() || p.RecallGeneralAllowed() {
			t.Fatalf("unregistered-only views must not expose recall: tools=%v sticky=%v deferred=%v recordOnly=%v",
				p.Tools, p.StickyTools, p.DeferredTools, p.RecallRecordOnlyProjection())
		}
		if p.RecallViewAllowed("unknown.view") || p.RecallViewAllowed("source.history") {
			t.Fatalf("unregistered-only views must fail closed: grants=%v", p.RecallViewGrants)
		}
	})
}

func TestShippedProfilesRecallViewMigration(t *testing.T) {
	t.Run("shipped stock profiles migrate legacy readers to recall_views without callable retired names", func(t *testing.T) {
		profiles, err := LoadToolProfiles()
		testutil.FailErr(t, "LoadToolProfiles", err)
		byID := make(map[string]ToolProfile, len(profiles))
		for _, p := range profiles {
			byID[p.ID] = p
		}
		retiredNames := []string{
			"held_result", "source_history", "worker_history", "read_findings", "read_review",
			"scan_list", "scan_summary", "scan_query", "scan_compare",
		}
		for id, p := range byID {
			for _, name := range retiredNames {
				if p.ToolAllowed(name) {
					t.Fatalf("shipped profile %q still allows retired tool %q", id, name)
				}
			}
			if id != "coordinator" && p.RecallViewAllowed("worker.history") {
				t.Fatalf("non-coordinator shipped profile %q must not grant worker.history", id)
			}
		}
		coord := byID["coordinator"]
		for _, view := range []string{"shared.findings", "workflow.review", "worker.history", "source.history", "held.call", "scan.list", "scan.summary", "scan.findings", "scan.compare"} {
			if !coord.RecallViewAllowed(view) {
				t.Fatalf("coordinator profile missing expected recall view %q", view)
			}
		}
		worker := byID["worker_readonly"]
		for _, view := range []string{"shared.findings", "workflow.review", "source.history", "held.call"} {
			if !worker.RecallViewAllowed(view) {
				t.Fatalf("worker_readonly profile missing expected recall view %q", view)
			}
		}
		planWrite := byID["plan_write_only"]
		if !planWrite.RecallViewAllowed("shared.findings") || !planWrite.RecallViewAllowed("workflow.review") || planWrite.RecallViewAllowed("source.history") {
			t.Fatalf("plan_write_only unexpected views: grants=%v", planWrite.RecallViewGrants)
		}
	})
}
