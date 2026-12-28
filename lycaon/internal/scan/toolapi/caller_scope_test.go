package toolapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCallerScopeNarrowScanAndCoverageHelpers(t *testing.T) {
	folder := AuthorizedFolder{
		RootID:        "root-a",
		Incarnation:   "inc-1",
		CanonicalPath: "/repo/a",
		Inventory: scanfindings.InventoryScope{
			RootPath:   "/repo/a",
			Restricted: true,
			Readable:   func(p string) bool { return strings.HasPrefix(p, "pkg/") },
		},
	}
	scope := CallerScope{Enforced: true, ProjectID: "proj-a", Folders: []AuthorizedFolder{folder}}

	rec := api.CodeScan{
		ID:             "scan-1",
		CanonicalPath:  "/repo/a",
		Status:         api.CodeScanStatusComplete,
		CoverageStatus: api.ScanCoverageComplete,
		TargetPaths:    []string{"pkg/a.go", "secret/b.go"},
		DeletedPaths:   []string{"pkg/old.go", "secret/old.go"},
		FindingsCount:  2,
		FindingsStored: 2,
		Findings: []api.SecurityFinding{
			{RuleID: "r.vis", Level: api.FindingLevelHigh, Locations: []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}}},
			{RuleID: "r.hid", Level: api.FindingLevelHigh, Locations: []api.SecurityFindingLocation{{URI: "secret/b.go", StartLine: 2}}},
		},
		Warnings: []api.ScanWarning{
			{File: "pkg/a.go", Kind: api.ScanWarningFilePartialParse, Message: "ok warn"},
			{File: "secret/b.go", Kind: api.ScanWarningFilePartialParse, Message: "hidden warn"},
		},
		Ignored: []api.ScanIgnoredFinding{
			{File: "pkg/a.go", RuleID: "r.ig1", Reason: "ok"},
			{File: "secret/b.go", RuleID: "r.ig2", Reason: "hidden"},
		},
		TopLocations: []api.BoardScanTopLocation{
			{URI: "pkg/a.go", StartLine: 1},
			{URI: "secret/b.go", StartLine: 2},
		},
		Guidance: []api.ScanGuidanceSummary{
			{Code: "G1", RuleID: "r.vis", File: "pkg/a.go", Message: "vis"},
			{Code: "G2", RuleID: "r.hid", File: "secret/b.go", Message: "hid"},
		},
		Result: json.RawMessage(`{"raw":true}`),
	}

	narrowed, counts, withheld := scope.NarrowScan(rec, folder)
	if !withheld || !counts.Known || narrowed.FindingsCount != 1 {
		t.Fatalf("NarrowScan unexpected: withheld=%v known=%v count=%d", withheld, counts.Known, narrowed.FindingsCount)
	}
	if len(narrowed.TargetPaths) != 1 || len(narrowed.DeletedPaths) != 1 || len(narrowed.Warnings) != 1 ||
		len(narrowed.Ignored) != 1 || len(narrowed.TopLocations) != 1 || len(narrowed.Guidance) != 1 || narrowed.Result != nil {
		t.Fatalf("NarrowScan failed to filter fields: %+v", narrowed)
	}

	// Restricted pruned scan leaves counts unknown and clears summary counts.
	pruned := rec
	pruned.DetailPrunedAt = "2026-04-02T00:00:00Z"
	pruned.Findings = nil
	narrowedPruned, pCounts, pWithheld := scope.NarrowScan(pruned, folder)
	if !pWithheld || pCounts.Known || narrowedPruned.FindingsCount != 0 || narrowedPruned.CoverageStatus != "" {
		t.Fatalf("restricted pruned scan should clear unknown counts: withheld=%v known=%v rec=%+v", pWithheld, pCounts.Known, narrowedPruned)
	}

	// Legacy pass with no frozen required roots matches by folder path.
	legacy := scanbase.FullPass{
		ID: "pass-legacy", CanonicalPath: "/repo/a",
		Members: []scanbase.FullPassMember{
			{CanonicalPath: "/repo/a", ScannerID: "opengrep"},
			{CanonicalPath: "/repo/other", ScannerID: "gitleaks"},
		},
	}
	scopedLegacy, omitted, _ := scope.ScopeFullPass(legacy)
	if !omitted || len(scopedLegacy.Members) != 1 || scopedLegacy.Members[0].ScannerID != "opengrep" {
		t.Fatalf("ScopeFullPass legacy = omitted=%v members=%+v", omitted, scopedLegacy.Members)
	}

	// Coverage aggregation across complete, bounded, partial, unavailable, and missing categories.
	if got := coverageOfScopedScans([]*api.CodeScan{{CoverageStatus: api.ScanCoverageComplete}}, nil, false); got != api.ScanCoverageComplete {
		t.Fatalf("complete coverage = %q", got)
	}
	if got := coverageOfScopedScans([]*api.CodeScan{{CoverageStatus: api.ScanCoverageBounded}}, nil, false); got != api.ScanCoverageBounded {
		t.Fatalf("bounded coverage = %q", got)
	}
	if got := coverageOfScopedScans([]*api.CodeScan{{CoverageStatus: api.ScanCoveragePartial}}, nil, false); got != api.ScanCoveragePartial {
		t.Fatalf("partial coverage = %q", got)
	}
	if got := coverageOfScopedScans([]*api.CodeScan{{CoverageStatus: api.ScanCoverageUnavailable}}, nil, false); got != api.ScanCoverageUnavailable {
		t.Fatalf("unavailable coverage = %q", got)
	}
	if got := coverageOfScopedScans(nil, []scanbase.RequiredRoot{{MissingCategories: []api.ScanCategory{api.ScanCategorySAST}}}, false); got != api.ScanCoveragePartial {
		t.Fatalf("missing category coverage = %q", got)
	}
}

func TestScopedScanListQueryPackAndCompareViews(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "toolapi-scope-views.db")
	sqlStore := scanbase.NewSQLStore(store)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)
	dirA := t.TempDir()
	canonA, err := scanbase.CanonicalPath(dirA)
	testutil.FailErr(t, "canonical dirA", err)
	t0 := time.Date(2026, 4, 2, 21, 0, 0, 0, time.UTC)

	seedScan := func(id, assessID, scanner string, findings []api.SecurityFinding, warnings []api.ScanWarning, at time.Time) {
		t.Helper()
		rec := api.CodeScan{
			ID: id, AssessmentID: assessID, CanonicalPath: canonA,
			SourceSnapshotID: "snap-shared", ScannerID: scanner,
			Categories: []api.ScanCategory{api.ScanCategorySAST},
			Status:     api.CodeScanStatusPending, Trigger: api.ScanTriggerManual,
			TargetKind: api.ScanTargetFull,
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion: "v1", ScannerID: scanner, Engine: "test", Driver: "test",
				ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme: api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: api.ScanFingerprintScheme,
			SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope),
			CreatedAt: at,
		}
		testutil.FailErr(t, "insert "+id, sqlStore.Runs.Insert(ctx, rec, nil, ""))
		claimed, err := sqlStore.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "claim "+id, err)
		won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{FindingsCount: len(findings), Findings: findings, Warnings: warnings})
		testutil.FailErr(t, "complete "+id, err)
		if !won {
			t.Fatalf("MarkComplete lost for %s", id)
		}
		testutil.FailErr(t, "ingest "+id, sqlStore.Findings.SaveIngest(ctx, id, evidence.Record{
			Artifacts: map[string]any{
				"findings": findings, "findings_count": len(findings),
				"findings_stored": len(findings), "findings_merged": 0, "warnings": warnings,
			},
		}))
	}

	vis := api.SecurityFinding{
		RuleID: "r.vis", Level: api.FindingLevelHigh, Message: "visible",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-vis"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}},
	}
	hid := api.SecurityFinding{
		RuleID: "r.hid", Level: api.FindingLevelHigh, Message: "hidden",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-hid"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "secret/x.go", StartLine: 2}},
	}
	warns := []api.ScanWarning{
		{File: "pkg/a.go", Kind: api.ScanWarningFilePartialParse, Message: "ok"},
		{File: "secret/x.go", Kind: api.ScanWarningFilePartialParse, Message: "secret"},
	}
	seedScan("scan-scope-0001", "a1", "opengrep", []api.SecurityFinding{vis, hid}, warns, t0)
	seedScan("scan-scope-0002", "a2", "gitleaks", []api.SecurityFinding{vis, hid}, warns, t0.Add(time.Second))
	seedScan("scan-scope-0003", "a3", "opengrep", []api.SecurityFinding{vis, hid}, warns, t0.Add(2*time.Second))

	views := ResultViews{
		Reads:      sqlStore.Reads,
		FullPasses: sqlStore.FullPasses,
		ResolveScope: func(context.Context, tools.ToolContext) (CallerScope, error) {
			return CallerScope{
				Enforced: true,
				Folders: []AuthorizedFolder{{
					CanonicalPath: canonA,
					Inventory: scanfindings.InventoryScope{
						RootPath:   canonA,
						Restricted: true,
						Readable:   func(p string) bool { return strings.HasPrefix(p, "pkg/") },
					},
				}},
			}, nil
		},
	}
	tctx := tools.ToolContext{
		Source:  tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: dirA, IsPrimary: true}}},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// scan_list
	listOut, err := views.runScanList(ctx, map[string]any{"limit": 10}, tctx, coord)
	testutil.FailErr(t, "runScanList", err)
	if strings.Contains(listOut, "secret/x.go") {
		t.Fatalf("runScanList leaked hidden path: %s", listOut)
	}

	// scan_query coverage view
	covOut, err := views.runScanQuery(ctx, map[string]any{"scan_ids": []string{"scan-scope-0001"}, "view": "coverage"}, tctx, coord, nil)
	testutil.FailErr(t, "runScanQuery coverage", err)
	if strings.Contains(covOut, "secret/x.go") {
		t.Fatalf("coverage query leaked hidden warning: %s", covOut)
	}

	// scan_query groups view
	grpOut, err := views.runScanQuery(ctx, map[string]any{"scan_ids": []string{"scan-scope-0001"}, "view": "groups"}, tctx, coord, nil)
	testutil.FailErr(t, "runScanQuery groups", err)
	if strings.Contains(grpOut, "r.hid") {
		t.Fatalf("groups query leaked hidden rule: %s", grpOut)
	}

	// multi-scan scan_query and multi-scan scan_summary
	multiQ, err := views.runScanQuery(ctx, map[string]any{"scan_ids": []string{"scan-scope-0001", "scan-scope-0002"}}, tctx, coord, nil)
	testutil.FailErr(t, "multi-scan query", err)
	if strings.Contains(multiQ, "secret/x.go") {
		t.Fatalf("multi-scan query leaked hidden finding: %s", multiQ)
	}
	multiSum, err := views.runScanSummary(ctx, map[string]any{"scan_ids": []string{"scan-scope-0001", "scan-scope-0002"}, "view": "full"}, tctx, coord, nil)
	testutil.FailErr(t, "multi-scan summary", err)
	if strings.Contains(multiSum, "secret/x.go") || !strings.Contains(multiSum, `"withheld":true`) {
		t.Fatalf("multi-scan summary unexpected: %s", multiSum)
	}

	// scan_compare
	cmpOut, err := views.runScanCompare(ctx, map[string]any{"old_scan_id": "scan-scope-0001", "new_scan_id": "scan-scope-0003"}, tctx, coord, nil)
	testutil.FailErr(t, "runScanCompare", err)
	if strings.Contains(cmpOut, "secret/x.go") {
		t.Fatalf("runScanCompare leaked hidden finding: %s", cmpOut)
	}
}
