package toolapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanhints "github.com/lycaon/lycaon/internal/scan/hints"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
		ScanFindingCounts: api.ScanFindingCounts{
			FindingsCount:  2,
			FindingsStored: new(2),
			TopLocations: []api.BoardScanTopLocation{
				{URI: "pkg/a.go", StartLine: 1},
				{URI: "secret/b.go", StartLine: 2},
			},
		},
		ScanDetails: api.ScanDetails{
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
			Guidance: []api.ScanGuidanceSummary{
				{Code: "G1", RuleID: "r.vis", File: "pkg/a.go", Message: "vis"},
				{Code: "G2", RuleID: "r.hid", File: "secret/b.go", Message: "hid"},
			},
			Result: json.RawMessage(`{"raw":true}`),
		},
	}

	narrowed, counts, withheld := scope.NarrowScan(rec, folder)
	if !withheld || !counts.Known || narrowed.FindingsCount != 1 {
		t.Fatalf("NarrowScan unexpected: withheld=%v known=%v count=%d", withheld, counts.Known, narrowed.FindingsCount)
	}
	if len(narrowed.TargetPaths) != 1 || len(narrowed.DeletedPaths) != 1 || len(narrowed.Warnings) != 1 ||
		len(narrowed.Ignored) != 1 || len(narrowed.TopLocations) != 1 || len(narrowed.Guidance) != 1 || narrowed.Result != nil {
		t.Fatalf("NarrowScan failed to filter fields: %+v", narrowed)
	}

	// Restricted pruned scan leaves counts unknown and clears summary counts,
	// without claiming work is outside scope when no paths are outside scope.
	pruned := api.CodeScan{
		ID:             "scan-pruned",
		CanonicalPath:  "/repo/a",
		Status:         api.CodeScanStatusComplete,
		CoverageStatus: api.ScanCoverageComplete,
		DetailPrunedAt: "2026-04-02T00:00:00Z",
		ScanFindingCounts: api.ScanFindingCounts{
			FindingsCount:  2,
			FindingsStored: new(2),
		},
		ScanDetails: api.ScanDetails{Result: json.RawMessage(`{"raw":true}`)},
	}
	narrowedPruned, pCounts, pWithheld := scope.NarrowScan(pruned, folder)
	if pWithheld || pCounts.Known || !pCounts.Unchecked || narrowedPruned.FindingsCount != 0 || narrowedPruned.CoverageStatus != "" || narrowedPruned.Result != nil {
		t.Fatalf("restricted pruned scan mismatch: withheld=%v known=%v unchecked=%v rec=%+v", pWithheld, pCounts.Known, pCounts.Unchecked, narrowedPruned)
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
			ScanExecutionEvidence: api.ScanExecutionEvidence{
				ExecutionManifest: &api.ScanExecutionManifest{
					SchemaVersion: "v1", ScannerID: scanner, Engine: "test", Driver: "test",
					ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
					FingerprintScheme: api.ScanFingerprintScheme,
				},
				ExecutionFingerprint: strings.Repeat("b", 64),
				FingerprintScheme:    api.ScanFingerprintScheme,
				SourceCaptureQuality: "exact",
				SourceAdmissionMode:  string(sourcesnapshot.AdmissionScope),
			},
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
	visNew := api.SecurityFinding{
		RuleID: "r.vis.new", Level: api.FindingLevelHigh, Message: "visible new",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-vis-new"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/b.go", StartLine: 3}},
	}
	hidNew := api.SecurityFinding{
		RuleID: "r.hid.new", Level: api.FindingLevelHigh, Message: "hidden new",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-hid-new"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "secret/y.go", StartLine: 4}},
	}
	warns := []api.ScanWarning{
		{File: "pkg/a.go", Kind: api.ScanWarningFilePartialParse, Message: "ok"},
		{File: "secret/x.go", Kind: api.ScanWarningFilePartialParse, Message: "secret"},
	}
	seedScan("scan-scope-0001", "a1", "opengrep", []api.SecurityFinding{vis, hid}, nil, t0)
	seedScan("scan-scope-0002", "a2", "gitleaks", []api.SecurityFinding{vis, hid}, warns, t0.Add(time.Second))
	seedScan("scan-scope-0003", "a3", "opengrep", []api.SecurityFinding{vis, hid, visNew, hidNew}, nil, t0.Add(2*time.Second))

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
	for _, wantID := range []string{"scan-scope-0001", "scan-scope-0002", "scan-scope-0003"} {
		if !strings.Contains(listOut, wantID) {
			t.Fatalf("runScanList omitted allowed scan %s: %s", wantID, listOut)
		}
	}

	assertScopedListStaysCompact(t, sqlStore, views, tctx, coord, canonA, []api.SecurityFinding{vis, hid}, t0.Add(3*time.Second))

	// scan_query coverage view
	covOut, err := views.runScanQuery(ctx, map[string]any{"scan_ids": []string{"scan-scope-0002"}, "view": "coverage"}, tctx, coord, nil)
	testutil.FailErr(t, "runScanQuery coverage", err)
	if strings.Contains(covOut, "secret/x.go") {
		t.Fatalf("coverage query leaked hidden warning: %s", covOut)
	}
	if !strings.Contains(covOut, "pkg/a.go") {
		t.Fatalf("coverage query omitted allowed warning: %s", covOut)
	}

	// scan_query groups view
	grpOut, err := views.runScanQuery(ctx, map[string]any{"scan_ids": []string{"scan-scope-0001"}, "view": "groups"}, tctx, coord, nil)
	testutil.FailErr(t, "runScanQuery groups", err)
	if strings.Contains(grpOut, "r.hid") {
		t.Fatalf("groups query leaked hidden rule: %s", grpOut)
	}
	if !strings.Contains(grpOut, "r.vis") {
		t.Fatalf("groups query omitted allowed rule: %s", grpOut)
	}

	// multi-scan scan_query and multi-scan scan_summary
	multiQ, err := views.runScanQuery(ctx, map[string]any{"scan_ids": []string{"scan-scope-0001", "scan-scope-0002"}}, tctx, coord, nil)
	testutil.FailErr(t, "multi-scan query", err)
	if strings.Contains(multiQ, "secret/x.go") {
		t.Fatalf("multi-scan query leaked hidden finding: %s", multiQ)
	}
	if !strings.Contains(multiQ, "pkg/a.go") || !strings.Contains(multiQ, "r.vis") {
		t.Fatalf("multi-scan query omitted allowed finding: %s", multiQ)
	}
	multiSum, err := views.runScanSummary(ctx, map[string]any{"scan_ids": []string{"scan-scope-0001", "scan-scope-0002"}, "view": "full"}, tctx, coord, nil)
	testutil.FailErr(t, "multi-scan summary", err)
	if strings.Contains(multiSum, "secret/x.go") || !strings.Contains(multiSum, `"withheld":true`) {
		t.Fatalf("multi-scan summary unexpected: %s", multiSum)
	}
	if !strings.Contains(multiSum, "scan-scope-0001") || !strings.Contains(multiSum, "scan-scope-0002") {
		t.Fatalf("multi-scan summary omitted allowed scans: %s", multiSum)
	}

	// scan_compare
	cmpOut, err := views.runScanCompare(ctx, map[string]any{"old_scan_id": "scan-scope-0001", "new_scan_id": "scan-scope-0003"}, tctx, coord, nil)
	testutil.FailErr(t, "runScanCompare", err)
	if strings.Contains(cmpOut, "secret/x.go") || strings.Contains(cmpOut, "secret/y.go") {
		t.Fatalf("runScanCompare leaked hidden finding: %s", cmpOut)
	}
	if !strings.Contains(cmpOut, "pkg/b.go") || !strings.Contains(cmpOut, "r.vis.new") {
		t.Fatalf("runScanCompare omitted allowed new finding: %s", cmpOut)
	}
}

// assertScopedListStaysCompact lists a scan whose one readable finding carries
// guidance and target paths; the list shows none of them.
func assertScopedListStaysCompact(t *testing.T, sqlStore *scanbase.SQLStore, views ResultViews, tctx tools.ToolContext, coord *scanbase.CoordinatorImpl, root string, findings []api.SecurityFinding, at time.Time) {
	t.Helper()
	ctx := t.Context()
	testutil.FailErr(t, "insert compact scan", sqlStore.Runs.Insert(ctx, api.CodeScan{
		ID:                "scan-scope-compact",
		AssessmentID:      "a-compact",
		CanonicalPath:     root,
		ScannerID:         "opengrep",
		Categories:        []api.ScanCategory{api.ScanCategorySAST},
		Status:            api.CodeScanStatusComplete,
		TargetKind:        api.ScanTargetPaths,
		TargetPaths:       []string{"pkg/a.go"},
		DeletedPaths:      []string{"pkg/old.go"},
		ScanFindingCounts: api.ScanFindingCounts{FindingsCount: 2},
		CreatedAt:         at,
	}, nil, ""))
	testutil.FailErr(t, "save compact ingest", sqlStore.Findings.SaveIngest(ctx, "scan-scope-compact", evidence.Record{
		GateVerdict: string(evidence.GateVerdictPassed),
		Artifacts: map[string]any{
			"findings":        findings,
			"findings_count":  2,
			"findings_stored": 2,
			"findings_merged": 0,
			"guidance": []api.ScanGuidanceSummary{
				{Code: "SCAN_VIS", RuleID: "r.vis", Message: "readable guidance that must not bloat scan_list"},
				{Code: "SCAN_HID", RuleID: "r.hid", Message: "hidden guidance that must never appear"},
			},
		},
	}))
	compactOut, err := views.runScanList(ctx, map[string]any{"limit": 10}, tctx, coord)
	testutil.FailErr(t, "runScanList compact", err)
	if strings.Contains(compactOut, "readable guidance that must not bloat scan_list") || strings.Contains(compactOut, "hidden guidance that must never appear") {
		t.Fatalf("scoped scan_list leaked guidance detail: %s", compactOut)
	}
	var compactResp ListScansResponse
	testutil.FailErr(t, "unmarshal compact scan_list", json.Unmarshal([]byte(compactOut), &compactResp))
	var compactScan *api.CodeScan
	for i := range compactResp.Scans {
		if compactResp.Scans[i].ID == "scan-scope-compact" {
			compactScan = &compactResp.Scans[i]
			break
		}
	}
	if compactScan == nil {
		t.Fatalf("scoped scan_list omitted scan-scope-compact: %+v", compactResp.Scans)
	}
	if compactScan.FindingsCount != 1 {
		t.Fatalf("scan-scope-compact FindingsCount = %d, want 1", compactScan.FindingsCount)
	}
	if len(compactScan.Guidance) != 0 || len(compactScan.TargetPaths) != 0 || len(compactScan.DeletedPaths) != 0 || len(compactScan.Findings) != 0 || compactScan.Result != nil {
		t.Fatalf("scoped scan_list did not project compact fields: guidance=%d target_paths=%v deleted_paths=%v findings=%d result=%v",
			len(compactScan.Guidance), compactScan.TargetPaths, compactScan.DeletedPaths, len(compactScan.Findings), compactScan.Result != nil)
	}
}

type receiptSnapshotHookHandle struct {
	db.ReadHandle
	onBeginRead func(call int)
	calls       atomic.Int64
}

func (h *receiptSnapshotHookHandle) UnwrapHandle() db.Handle { return h.ReadHandle }

func (h *receiptSnapshotHookHandle) BeginReadTx(ctx context.Context) (*sql.Tx, error) {
	tx, err := h.ReadHandle.BeginReadTx(ctx)
	if err != nil {
		return nil, err
	}
	var dummy int
	if err := tx.QueryRowContext(ctx, "SELECT 1 FROM sqlite_master LIMIT 1").Scan(&dummy); err != nil && !errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return nil, err
	}
	call := int(h.calls.Add(1))
	if h.onBeginRead != nil {
		h.onBeginRead(call)
	}
	return tx, nil
}

func seedPruneSnapshotPass(t *testing.T, ctx context.Context, rawDB db.Handle, sqlStore *scanbase.SQLStore, canonA string, t0 time.Time) {
	t.Helper()
	findings := []api.SecurityFinding{
		{
			RuleID: "r.one", Level: api.FindingLevelHigh, Message: "one",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}},
		},
		{
			RuleID: "r.two", Level: api.FindingLevelHigh, Message: "two",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-2"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/b.go", StartLine: 2}},
		},
	}
	rec := api.CodeScan{
		ID: "scan-prune-snap", AssessmentID: "assess-prune-snap", CanonicalPath: canonA,
		SourceSnapshotID: "snap-prune", ScannerID: "opengrep",
		Categories: []api.ScanCategory{api.ScanCategorySAST},
		Status:     api.CodeScanStatusPending, Trigger: api.ScanTriggerManual,
		TargetKind: api.ScanTargetFull,
		ScanExecutionEvidence: api.ScanExecutionEvidence{
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion: "v1", ScannerID: "opengrep", Engine: "test", Driver: "test",
				ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme: api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64),
			FingerprintScheme:    api.ScanFingerprintScheme,
			SourceCaptureQuality: "exact",
			SourceAdmissionMode:  string(sourcesnapshot.AdmissionScope),
		},
		CreatedAt: t0,
	}
	testutil.FailErr(t, "insert scan", sqlStore.Runs.Insert(ctx, rec, nil, ""))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim scan", err)
	won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{FindingsCount: 2, Findings: findings})
	testutil.FailErr(t, "complete scan", err)
	if !won {
		t.Fatal("MarkComplete lost")
	}
	testutil.FailErr(t, "save ingest", sqlStore.Findings.SaveIngest(ctx, rec.ID, evidence.Record{
		Artifacts: map[string]any{
			"findings": findings, "findings_count": 2, "findings_stored": 2, "findings_merged": 1,
		},
	}))

	testutil.FailErr(t, "insert pass", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-prune-snap", CanonicalPath: canonA, Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, StartOrder: 1,
		RequiredRoots: []scanbase.RequiredRoot{
			{RootID: "root-a", Incarnation: "inc-1", ProjectID: "proj-a", CanonicalPath: canonA, Scanners: []string{"opengrep"}},
		},
	}))
	ts := t0.UTC().Format(time.RFC3339)
	_, err = rawDB.ExecContext(ctx, `
		INSERT OR IGNORE INTO security_assessments (
			id, canonical_path, source_snapshot_id, required_scanners_json, is_complete,
			target_kind, target_paths_json, deleted_paths_json, trigger, created_at
		) VALUES ('pass-prune-snap', ?, 'snap-prune', '["opengrep"]', 1, 'full', '[]', '[]', 'manual', ?)`, canonA, ts)
	testutil.FailErr(t, "insert assessment", err)
	_, err = rawDB.ExecContext(ctx,
		`INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES ('pass-prune-snap', 'scan-prune-snap', ?)`, ts)
	testutil.FailErr(t, "bind scan", err)
}

// TestFullPassReceiptOneSnapshotPrunedAndConcurrentPrune proves that:
//   - FullPassForReceipt reads pass, hydrated scans (with DetailPrunedAt,
//     FindingsMerged, coverage, counts), and scan paths in ONE SQLite snapshot;
//   - a pruned member keeps known totals for an unrestricted profile (even with
//     a Readable path predicate) and hides counts for a restricted profile;
//   - pruning concurrently during the read never splits the pass receipt;
//   - a frozen required root with empty ProjectID is rejected for a named project.
func TestFullPassReceiptOneSnapshotPrunedAndConcurrentPrune(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "receipt-snapshot-prune.db")
	hook := &receiptSnapshotHookHandle{ReadHandle: rawDB}
	sqlStore := scanbase.NewSQLStore(hook)
	dirA := t.TempDir()
	canonA, err := scanbase.CanonicalPath(dirA)
	testutil.FailErr(t, "canonical dirA", err)
	t0 := time.Date(2026, 4, 2, 22, 0, 0, 0, time.UTC)
	seedPruneSnapshotPass(t, ctx, rawDB, sqlStore, canonA, t0)

	pruneScan := func(pCtx context.Context) error {
		if _, err := rawDB.ExecContext(pCtx, `UPDATE code_scans SET result_json = NULL, ingest_json = NULL, guidance_json = NULL WHERE id = 'scan-prune-snap'`); err != nil {
			return err
		}
		if _, err := rawDB.ExecContext(pCtx, `DELETE FROM scan_finding_sets WHERE scan_id = 'scan-prune-snap'`); err != nil {
			return err
		}
		_, err := rawDB.ExecContext(pCtx, `INSERT INTO history_pruned_bodies(class,owner_id,project_id,pruned_at,reason) VALUES('scan_detail','scan-prune-snap','proj-a','2026-04-02T22:05:00Z','retention_policy')`)
		return err
	}

	unrestrictedScope := CallerScope{
		Enforced: true, ProjectID: "proj-a",
		Folders: []AuthorizedFolder{{
			RootID: "root-a", Incarnation: "inc-1", CanonicalPath: canonA,
			Inventory: scanfindings.InventoryScope{
				RootPath:   canonA,
				Restricted: false,
				Readable:   func(p string) bool { return !strings.HasPrefix(p, ".paintedwolf/recovery/") },
			},
		}},
	}
	restrictedScope := CallerScope{
		Enforced: true, ProjectID: "proj-a",
		Folders: []AuthorizedFolder{{
			RootID: "root-a", Incarnation: "inc-1", CanonicalPath: canonA,
			Inventory: scanfindings.InventoryScope{
				RootPath:   canonA,
				Restricted: true,
				Readable:   func(p string) bool { return strings.HasPrefix(p, "pkg/") },
			},
		}},
	}

	views := ResultViews{Reads: sqlStore.Reads, FullPasses: sqlStore.FullPasses}

	// 1. Pruning concurrently while reading must not split the pass receipt and
	// must open exactly ONE snapshot.
	var once sync.Once
	var pruneErr error
	hook.calls.Store(0)
	hook.onBeginRead = func(call int) {
		if call != 1 {
			return
		}
		once.Do(func() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				pruneErr = pruneScan(context.Background())
			}()
			<-done
		})
	}
	concRaw, err := views.SummarizeFullPass(ctx, "pass-prune-snap", "full", nil, unrestrictedScope)
	testutil.FailErr(t, "SummarizeFullPass during concurrent prune", err)
	testutil.FailErr(t, "concurrent prune", pruneErr)
	if hook.calls.Load() != 1 {
		t.Fatalf("SummarizeFullPass opened %d snapshots, want 1", hook.calls.Load())
	}
	var concReceipt ScanPackToolResult
	testutil.FailErr(t, "unmarshal concurrent receipt", json.Unmarshal([]byte(concRaw), &concReceipt))
	if concReceipt.FindingsCount != 2 || len(concReceipt.Findings) != 2 {
		t.Fatalf("concurrent prune split receipt: count=%d findings=%d", concReceipt.FindingsCount, len(concReceipt.Findings))
	}
	hook.onBeginRead = nil

	// 2. Now that detail is pruned, unrestricted profile WITH a Readable path
	// predicate still keeps its known per-scan total (2) while omitting the
	// un-derivable merged total (FindingsStored == 0); restricted profile hides counts.
	unresRaw, err := views.SummarizeFullPass(ctx, "pass-prune-snap", "summary", nil, unrestrictedScope)
	testutil.FailErr(t, "unrestricted pruned SummarizeFullPass", err)
	var unresReceipt ScanPackToolResult
	testutil.FailErr(t, "unmarshal unrestricted pruned", json.Unmarshal([]byte(unresRaw), &unresReceipt))
	if unresReceipt.FindingsCount != 2 || len(unresReceipt.PerScan) != 1 || unresReceipt.PerScan[0].FindingsCount != 2 ||
		unresReceipt.FindingsStored != 0 || !unresReceipt.DetailsUnavailable || unresReceipt.Withheld || unresReceipt.Message != "" {
		t.Fatalf("unrestricted pruned receipt mismatch: count=%d stored=%d unavail=%v withheld=%v msg=%q per_scan=%+v",
			unresReceipt.FindingsCount, unresReceipt.FindingsStored, unresReceipt.DetailsUnavailable, unresReceipt.Withheld, unresReceipt.Message, unresReceipt.PerScan)
	}

	resRaw, err := views.SummarizeFullPass(ctx, "pass-prune-snap", "summary", nil, restrictedScope)
	testutil.FailErr(t, "restricted pruned SummarizeFullPass", err)
	var resReceipt ScanPackToolResult
	testutil.FailErr(t, "unmarshal restricted pruned", json.Unmarshal([]byte(resRaw), &resReceipt))
	if resReceipt.FindingsCount != 0 || resReceipt.FindingsStored != 0 || !resReceipt.DetailsUnavailable || resReceipt.Withheld || resReceipt.Message != "" {
		t.Fatalf("restricted pruned receipt mismatch: count=%d stored=%d unavail=%v withheld=%v msg=%q",
			resReceipt.FindingsCount, resReceipt.FindingsStored, resReceipt.DetailsUnavailable, resReceipt.Withheld, resReceipt.Message)
	}

	// 3. Frozen root with empty ProjectID must NOT match a named project scope.
	emptyProjPass := scanbase.FullPass{
		ID: "pass-empty-proj", CanonicalPath: canonA,
		RequiredRoots: []scanbase.RequiredRoot{
			{RootID: "root-a", Incarnation: "inc-1", ProjectID: "", CanonicalPath: canonA},
		},
		Members: []scanbase.FullPassMember{{CanonicalPath: canonA, ScannerID: "opengrep"}},
	}
	scopedEmpty, omitted, _ := unrestrictedScope.ScopeFullPass(emptyProjPass)
	if !omitted || len(scopedEmpty.RequiredRoots) != 0 || len(scopedEmpty.Members) != 0 {
		t.Fatalf("empty ProjectID frozen root should be rejected for named project: omitted=%v roots=%d members=%d",
			omitted, len(scopedEmpty.RequiredRoots), len(scopedEmpty.Members))
	}
}

// TestFullPassReceiptMixedPrunedAndOverlappingScannersAndMissingPass proves:
//   - mixed retained + pruned scanners keep known per-scan totals and omit
//     FindingsStored rather than stating a partial merged count;
//   - two pruned scanners with overlapping advisories keep per-scan totals and
//     never infer a merged total of 2;
//   - a disappeared pass in fullPassReceiptFromSnapshot returns ScanPassNotFound
//     without falling through to stale fallback data;
//   - a snapshot with no paths entry for a scan does not fall through to Reads.
func TestFullPassReceiptMixedPrunedAndOverlappingScannersAndMissingPass(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "receipt-mixed-pruned.db")
	sqlStore := scanbase.NewSQLStore(rawDB)
	dirA := t.TempDir()
	canonA, err := scanbase.CanonicalPath(dirA)
	testutil.FailErr(t, "canonical dirA", err)
	t0 := time.Date(2026, 4, 2, 23, 0, 0, 0, time.UTC)

	sharedFinding := api.SecurityFinding{
		RuleID: "r.adv", Level: api.FindingLevelHigh, Message: "shared advisory",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-adv"},
		Tool:         api.ToolDescriptor{DriverID: "scanner"},
		Locations:    []api.SecurityFindingLocation{{URI: "go.mod", StartLine: 5}},
		Properties: &api.SecurityFindingProperties{
			Lycaon: &api.SecurityFindingLycaonProperties{
				Advisory: &api.AdvisoryRef{OSVID: "GHSA-overlap-1"},
			},
		},
	}

	unrestrictedScope := CallerScope{
		Enforced: true, ProjectID: "proj-m",
		Folders: []AuthorizedFolder{{
			RootID: "root-m", Incarnation: "inc-1", CanonicalPath: canonA,
			Inventory: scanfindings.InventoryScope{RootPath: canonA},
		}},
	}
	views := ResultViews{Reads: sqlStore.Reads, FullPasses: sqlStore.FullPasses}

	// 1. Mixed retained + pruned scanners: per-scan totals [1, 1], FindingsCount=2,
	// FindingsStored=0 (cannot derive merged total when scanner B is pruned).
	mixedPass := scanbase.FullPass{
		ID: "pass-mixed", CanonicalPath: canonA,
		RequiredRoots: []scanbase.RequiredRoot{{RootID: "root-m", Incarnation: "inc-1", ProjectID: "proj-m", CanonicalPath: canonA, Scanners: []string{"osv", "trivy"}}},
		Members: []scanbase.FullPassMember{
			{
				CanonicalPath: canonA, ScannerID: "osv", Phase: api.FullPassMemberStarted,
				Scan: &api.CodeScan{
					ID: "scan-osv", CanonicalPath: canonA, ScannerID: "osv", Status: api.CodeScanStatusComplete,
					CoverageStatus: api.ScanCoverageComplete, SourceSnapshotID: "snap-m",
					ScanFindingCounts: api.ScanFindingCounts{FindingsCount: 1, FindingsStored: new(1)}, ScanDetails: api.ScanDetails{Findings: []api.SecurityFinding{sharedFinding}},
				},
			},
			{
				CanonicalPath: canonA, ScannerID: "trivy", Phase: api.FullPassMemberStarted,
				Scan: &api.CodeScan{
					ID: "scan-trivy", CanonicalPath: canonA, ScannerID: "trivy", Status: api.CodeScanStatusComplete,
					CoverageStatus: api.ScanCoverageComplete, SourceSnapshotID: "snap-m",
					DetailPrunedAt: "2026-04-02T23:05:00Z", ScanFindingCounts: api.ScanFindingCounts{FindingsCount: 1, FindingsStored: new(1)},
				},
			},
		},
	}
	// Pass an empty non-nil scanPaths map to also prove no fallback to Reads.LoadPaths.
	mixedRaw, err := views.FullPassReceipt(ctx, mixedPass, ReceiptOptions{scope: unrestrictedScope, scanPaths: map[string][]string{}})
	testutil.FailErr(t, "mixed retained+pruned FullPassReceipt", err)
	var mixedReceipt ScanPackToolResult
	testutil.FailErr(t, "unmarshal mixed receipt", json.Unmarshal([]byte(mixedRaw), &mixedReceipt))
	if mixedReceipt.FindingsCount != 2 || mixedReceipt.FindingsStored != 0 || len(mixedReceipt.PerScan) != 2 ||
		mixedReceipt.PerScan[0].FindingsCount != 1 || mixedReceipt.PerScan[1].FindingsCount != 1 {
		t.Fatalf("mixed retained+pruned mismatch: count=%d stored=%d per_scan=%+v", mixedReceipt.FindingsCount, mixedReceipt.FindingsStored, mixedReceipt.PerScan)
	}

	// 2. Both scanners pruned with overlapping advisories: keep per-scan totals [1, 1]
	// and FindingsCount=2, never infer FindingsStored=2.
	bothPruned := mixedPass
	bothPruned.Members = append([]scanbase.FullPassMember(nil), mixedPass.Members...)
	prunedFirst := *bothPruned.Members[0].Scan
	prunedFirst.DetailPrunedAt = "2026-04-02T23:05:00Z"
	prunedFirst.Findings = nil
	bothPruned.Members[0].Scan = &prunedFirst

	bothRaw, err := views.FullPassReceipt(ctx, bothPruned, ReceiptOptions{scope: unrestrictedScope, scanPaths: map[string][]string{}})
	testutil.FailErr(t, "both pruned overlapping FullPassReceipt", err)
	var bothReceipt ScanPackToolResult
	testutil.FailErr(t, "unmarshal both pruned", json.Unmarshal([]byte(bothRaw), &bothReceipt))
	if bothReceipt.FindingsCount != 2 || bothReceipt.FindingsStored != 0 || len(bothReceipt.PerScan) != 2 ||
		bothReceipt.PerScan[0].FindingsCount != 1 || bothReceipt.PerScan[1].FindingsCount != 1 {
		t.Fatalf("both pruned overlapping mismatch: count=%d stored=%d per_scan=%+v", bothReceipt.FindingsCount, bothReceipt.FindingsStored, bothReceipt.PerScan)
	}

	// 3. Disappeared pass in fullPassReceiptFromSnapshot returns ScanPassNotFound
	// directly without falling through to stale fallback pass data.
	missingPass := scanbase.FullPass{ID: "pass-disappeared", CanonicalPath: canonA, RequestedAt: t0}
	_, err = views.fullPassReceiptFromSnapshot(ctx, missingPass, ReceiptOptions{scope: unrestrictedScope}, nil)
	rej := toolrejection.AsToolReject(err)
	if rej == nil || rej.Code != policycode.ScanPassNotFound {
		t.Fatalf("fullPassReceiptFromSnapshot for disappeared pass = %v, want tool rejection %s", err, policycode.ScanPassNotFound)
	}
}

// TestScanSummaryPassIDAndScanIDsParityOnMixedPrunedPass proves that querying
// the same persisted mixed retained + pruned pass by pass_id (SummarizeFullPass)
// and by scan_ids (scanPackReceipt) yields identical aggregate counts and
// structured flags under both unrestricted and restricted views.
func TestScanSummaryPassIDAndScanIDsParityOnMixedPrunedPass(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "receipt-mixed-parity.db")
	sqlStore := scanbase.NewSQLStore(rawDB)
	dirA := t.TempDir()
	canonA, err := scanbase.CanonicalPath(dirA)
	testutil.FailErr(t, "canonical dirA", err)
	t0 := time.Date(2026, 4, 2, 23, 0, 0, 0, time.UTC)

	sharedFinding := api.SecurityFinding{
		RuleID: "r.adv", Level: api.FindingLevelHigh, Message: "shared advisory",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-adv"},
		Tool:         api.ToolDescriptor{DriverID: "scanner"},
		Locations:    []api.SecurityFindingLocation{{URI: "go.mod", StartLine: 5}},
		Properties: &api.SecurityFindingProperties{
			Lycaon: &api.SecurityFindingLycaonProperties{
				Advisory: &api.AdvisoryRef{OSVID: "GHSA-overlap-1"},
			},
		},
	}
	unrestrictedScope := CallerScope{
		Enforced: true, ProjectID: "proj-m",
		Folders: []AuthorizedFolder{{
			RootID: "root-m", Incarnation: "inc-1", CanonicalPath: canonA,
			Inventory: scanfindings.InventoryScope{RootPath: canonA},
		}},
	}
	views := ResultViews{Reads: sqlStore.Reads, FullPasses: sqlStore.FullPasses}

	testutil.FailErr(t, "InsertFullPass mixed", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-mixed-sql", CanonicalPath: canonA, Scanners: []string{"osv", "trivy"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, StartOrder: 1,
		RequiredRoots: []scanbase.RequiredRoot{{
			RootID: "root-m", Incarnation: "inc-1", ProjectID: "proj-m", CanonicalPath: canonA,
			Scanners: []string{"osv", "trivy"},
		}},
	}))
	ts := t0.UTC().Format(time.RFC3339)
	_, err = rawDB.ExecContext(ctx, `
		INSERT OR IGNORE INTO security_assessments (
			id, canonical_path, source_snapshot_id, required_scanners_json, is_complete,
			target_kind, target_paths_json, deleted_paths_json, trigger, created_at
		) VALUES ('pass-mixed-sql', ?, 'snap-m', '["osv","trivy"]', 1, 'full', '[]', '[]', 'manual', ?)`, canonA, ts)
	testutil.FailErr(t, "insert mixed assessment", err)
	for _, m := range []struct {
		id, scanner string
		prune       bool
	}{
		{"scan-mixed-osv", "osv", false},
		{"scan-mixed-trivy", "trivy", true},
	} {
		rec := api.CodeScan{
			ID: m.id, AssessmentID: "pass-mixed-sql", CanonicalPath: canonA,
			SourceSnapshotID: "snap-m", ScannerID: m.scanner,
			Categories: []api.ScanCategory{api.ScanCategorySAST},
			Status:     api.CodeScanStatusPending, Trigger: api.ScanTriggerManual,
			TargetKind: api.ScanTargetFull,
			ScanExecutionEvidence: api.ScanExecutionEvidence{
				ExecutionManifest: &api.ScanExecutionManifest{
					SchemaVersion: "v1", ScannerID: m.scanner, Engine: "test", Driver: "test",
					ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
					FingerprintScheme: api.ScanFingerprintScheme,
				},
				ExecutionFingerprint: strings.Repeat("b", 64),
				FingerprintScheme:    api.ScanFingerprintScheme,
				SourceCaptureQuality: "exact",
				SourceAdmissionMode:  string(sourcesnapshot.AdmissionScope),
			},
			CreatedAt: t0,
		}
		testutil.FailErr(t, "Insert "+m.id, sqlStore.Runs.Insert(ctx, rec, nil, ""))
		claimed, err := sqlStore.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "ClaimNext "+m.id, err)
		won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{
			FindingsCount: 1, Findings: []api.SecurityFinding{sharedFinding},
		})
		testutil.FailErr(t, "MarkComplete "+m.id, err)
		if !won {
			t.Fatalf("MarkComplete lost for %s", m.id)
		}
		testutil.FailErr(t, "SaveIngest "+m.id, sqlStore.Findings.SaveIngest(ctx, m.id, evidence.Record{
			Artifacts: map[string]any{
				"findings": []api.SecurityFinding{sharedFinding}, "findings_count": 1, "findings_stored": 1, "findings_merged": 1,
			},
		}))
		_, err = rawDB.ExecContext(ctx,
			`INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES ('pass-mixed-sql', ?, ?)`, m.id, ts)
		testutil.FailErr(t, "bind "+m.id, err)
		if m.prune {
			_, err = rawDB.ExecContext(ctx, `UPDATE code_scans SET result_json = NULL, ingest_json = NULL, guidance_json = NULL WHERE id = ?`, m.id)
			testutil.FailErr(t, "clear detail "+m.id, err)
			_, err = rawDB.ExecContext(ctx, `DELETE FROM scan_finding_sets WHERE scan_id = ?`, m.id)
			testutil.FailErr(t, "delete finding set "+m.id, err)
			_, err = rawDB.ExecContext(ctx, `INSERT INTO history_pruned_bodies(class,owner_id,project_id,pruned_at,reason) VALUES('scan_detail',?,'proj-m','2026-04-02T23:05:00Z','retention_policy')`, m.id)
			testutil.FailErr(t, "record prune "+m.id, err)
		}
	}

	restrictedScope := CallerScope{
		Enforced: true, ProjectID: "proj-m",
		Folders: []AuthorizedFolder{{
			RootID: "root-m", Incarnation: "inc-1", CanonicalPath: canonA,
			Inventory: scanfindings.InventoryScope{
				RootPath:   canonA,
				Restricted: true,
				Readable:   func(rel string) bool { return rel == "go.mod" },
			},
		}},
	}
	for _, tc := range []struct {
		name           string
		scope          CallerScope
		wantCount      int
		wantPerScanCnt [2]int
	}{
		{"unrestricted", unrestrictedScope, 2, [2]int{1, 1}},
		{"restricted", restrictedScope, 1, [2]int{1, 0}},
	} {
		byPassRaw, err := views.SummarizeFullPass(ctx, "pass-mixed-sql", "summary", nil, tc.scope)
		testutil.FailErr(t, tc.name+" SummarizeFullPass", err)
		byIDsRaw, err := views.scanPackReceipt(ctx, []string{"scan-mixed-osv", "scan-mixed-trivy"}, ReceiptOptions{scope: tc.scope})
		testutil.FailErr(t, tc.name+" scanPackReceipt", err)
		var byPass, byIDs ScanPackToolResult
		testutil.FailErr(t, "unmarshal byPass", json.Unmarshal([]byte(byPassRaw), &byPass))
		testutil.FailErr(t, "unmarshal byIDs", json.Unmarshal([]byte(byIDsRaw), &byIDs))

		for label, got := range map[string]ScanPackToolResult{"pass_id": byPass, "scan_ids": byIDs} {
			if got.FindingsCount != tc.wantCount || got.FindingsStored != 0 ||
				!got.DetailsUnavailable || got.Withheld || got.Message != "" ||
				len(got.PerScan) != 2 ||
				got.PerScan[0].FindingsCount != tc.wantPerScanCnt[0] || got.PerScan[0].DetailsUnavailable ||
				got.PerScan[1].FindingsCount != tc.wantPerScanCnt[1] || !got.PerScan[1].DetailsUnavailable {
				t.Fatalf("%s (%s) mismatch: count=%d stored=%d unavail=%v withheld=%v msg=%q per_scan=%+v",
					tc.name, label, got.FindingsCount, got.FindingsStored, got.DetailsUnavailable, got.Withheld, got.Message, got.PerScan)
			}
		}
	}
}

func TestGuidanceMatchesByClusterKeyAcrossScopedQueryAndPack(t *testing.T) {
	resolver := scanbase.NewScanHintResolver(&scanhints.Config{
		DefaultHint: "SCAN_GENERAL_FINDING",
		RuleHints: map[string]string{
			"rule.r":  "SCAN_HINT_R",
			"rule.r1": "SCAN_HINT_SHARED",
			"rule.r2": "SCAN_HINT_SHARED",
		},
		Hints: map[string]scanhints.HintEntry{
			"SCAN_HINT_R":          {Message: "fix R", Severity: "error"},
			"SCAN_HINT_SHARED":     {Message: "fix shared", Severity: "warning"},
			"SCAN_GENERAL_FINDING": {Message: "default advice", Severity: "warning"},
		},
	})

	findingAt := func(rule, file string, line int, msg string) api.SecurityFinding {
		return api.SecurityFinding{
			RuleID:  rule,
			Message: msg,
			Locations: []api.SecurityFindingLocation{
				{URI: file, StartLine: line},
			},
		}
	}

	queryBoth := func(t *testing.T, id string, findings []api.SecurityFinding, guidance []api.ScanGuidanceSummary, req scanbase.QueryRequest) (scoped, normal *api.ScanQueryResponse) {
		t.Helper()
		var err error
		scopedReq := req
		scopedReq.Scope = &scanfindings.InventoryScope{}
		scoped, err = scanbase.QuerySecurityFindings(id, findings, guidance, scopedReq)
		testutil.FailErr(t, "QuerySecurityFindings(scoped)", err)
		normal, err = scanbase.QuerySecurityFindings(id, findings, guidance, req)
		testutil.FailErr(t, "QuerySecurityFindings", err)
		return scoped, normal
	}

	t.Run("case1_second_line_in_second_file_gets_its_own_file_row", func(t *testing.T) {
		raw := []api.SecurityFinding{
			findingAt("rule.r", "a.go", 10, "a10"),
			findingAt("rule.r", "b.go", 5, "b5"),
			findingAt("rule.r", "b.go", 20, "b20"),
		}
		guidance, stamped := resolver.ResolveWithHintCodes(raw)
		scoped, normal := queryBoth(t, "s-case1", stamped, guidance, scanbase.QueryRequest{ScanID: "s-case1", Offset: 2, Limit: 1})
		for name, resp := range map[string]*api.ScanQueryResponse{"scoped": scoped, "normal": normal} {
			if len(resp.Findings) != 1 || resp.Findings[0].Locations[0].URI != "b.go" || resp.Findings[0].Locations[0].StartLine != 20 {
				t.Fatalf("%s page findings = %+v, want b.go:20", name, resp.Findings)
			}
			if len(resp.Guidance) != 1 || resp.Guidance[0].File != "b.go" || resp.Guidance[0].Code != "SCAN_HINT_R" {
				t.Fatalf("%s page guidance = %+v, want single row for b.go", name, resp.Guidance)
			}
		}

		// Pack result across two folders: folder-b page with b.go:20 gets folder-b's b.go row only.
		folders := []folderMergedFindings{
			{RootID: "folder-a", Findings: stamped[:1], Guidance: guidance[:1]},
			{RootID: "folder-b", Findings: stamped[1:], Guidance: guidance},
		}
		packGuidance := guidanceForTaggedFindings(folders, []ScanPackFinding{
			{SecurityFinding: stamped[2], RootID: "folder-b"},
		})
		if len(packGuidance) != 1 || packGuidance[0].RootID != "folder-b" || packGuidance[0].File != "b.go" {
			t.Fatalf("pack case 1 guidance = %+v, want single folder-b row for b.go", packGuidance)
		}
	})

	t.Run("case2_two_rules_sharing_hint_code_in_one_file", func(t *testing.T) {
		raw := []api.SecurityFinding{
			findingAt("rule.r1", "a.go", 10, "r1"),
			findingAt("rule.r2", "a.go", 20, "r2"),
		}
		guidance, stamped := resolver.ResolveWithHintCodes(raw)
		scoped, normal := queryBoth(t, "s-case2", stamped, guidance, scanbase.QueryRequest{ScanID: "s-case2", Offset: 1, Limit: 1})
		for name, resp := range map[string]*api.ScanQueryResponse{"scoped": scoped, "normal": normal} {
			if len(resp.Findings) != 1 || resp.Findings[0].RuleID != "rule.r2" {
				t.Fatalf("%s page findings = %+v, want rule.r2", name, resp.Findings)
			}
			if len(resp.Guidance) != 1 || resp.Guidance[0].Code != "SCAN_HINT_SHARED" || resp.Guidance[0].File != "a.go" {
				t.Fatalf("%s page guidance = %+v, want shared row for a.go", name, resp.Guidance)
			}
		}
	})

	t.Run("case3_two_findings_of_one_cluster_return_row_once", func(t *testing.T) {
		raw := []api.SecurityFinding{
			findingAt("rule.r", "a.go", 10, "first"),
			findingAt("rule.r", "a.go", 20, "second"),
		}
		guidance, stamped := resolver.ResolveWithHintCodes(raw)
		scoped, normal := queryBoth(t, "s-case3", stamped, guidance, scanbase.QueryRequest{ScanID: "s-case3", Offset: 0, Limit: 10})
		for name, resp := range map[string]*api.ScanQueryResponse{"scoped": scoped, "normal": normal} {
			if len(resp.Findings) != 2 {
				t.Fatalf("%s page findings = %d, want 2", name, len(resp.Findings))
			}
			if len(resp.Guidance) != 1 || resp.Guidance[0].File != "a.go" {
				t.Fatalf("%s page guidance = %+v, want single deduplicated row for a.go", name, resp.Guidance)
			}
		}
	})

	t.Run("case4_ruleless_finding_on_other_file_does_not_leak_while_true_general_stays", func(t *testing.T) {
		raw := []api.SecurityFinding{
			findingAt("rule.r", "a.go", 10, "in a"),
			findingAt("", "b.go", 15, "ruleless in b"),
		}
		guidance, stamped := resolver.ResolveWithHintCodes(raw)
		guidanceWithGeneral := append(append([]api.ScanGuidanceSummary(nil), guidance...), api.ScanGuidanceSummary{
			Code: "SCAN_BANNER", Message: "true general note",
		})
		scoped, normal := queryBoth(t, "s-case4", stamped, guidanceWithGeneral, scanbase.QueryRequest{ScanID: "s-case4", Offset: 0, Limit: 1})
		for name, resp := range map[string]*api.ScanQueryResponse{"scoped": scoped, "normal": normal} {
			if len(resp.Findings) != 1 || resp.Findings[0].Locations[0].URI != "a.go" {
				t.Fatalf("%s page findings = %+v, want a.go", name, resp.Findings)
			}
			if len(resp.Guidance) != 2 || resp.Guidance[0].File != "a.go" || resp.Guidance[1].Code != "SCAN_BANNER" {
				t.Fatalf("%s page guidance = %+v, want [a.go, SCAN_BANNER] without b.go leak", name, resp.Guidance)
			}
		}

		// Pack result across two folders: ruleless finding on b.go must not leak onto a.go page.
		folders := []folderMergedFindings{
			{RootID: "folder-a", Findings: stamped, Guidance: guidance},
			{RootID: "folder-b", Findings: stamped[1:], Guidance: guidance[1:]},
		}
		packGuidance := guidanceForTaggedFindings(folders, []ScanPackFinding{
			{SecurityFinding: stamped[0], RootID: "folder-a"},
		})
		if len(packGuidance) != 1 || packGuidance[0].RootID != "folder-a" || packGuidance[0].File != "a.go" {
			t.Fatalf("pack case 4 guidance = %+v, want only folder-a row for a.go", packGuidance)
		}
	})

	t.Run("merge_by_advisory_preserves_hint_code_when_rule_changes", testGuidanceMergeByAdvisoryPreservesHintCode)
}

func testGuidanceMergeByAdvisoryPreservesHintCode(t *testing.T) {
	adv := func(id, alias string) *api.AdvisoryRef {
		return &api.AdvisoryRef{
			OSVID:   id,
			Aliases: []string{alias},
			Package: &api.AdvisoryPackageRef{Name: "lodash", Version: "4.17.20", Ecosystem: "npm"},
		}
	}
	first := api.SecurityFinding{
		RuleID:    "TRIVY-1",
		Tool:      api.ToolDescriptor{DriverID: "trivy"},
		Locations: []api.SecurityFindingLocation{{URI: "package-lock.json", StartLine: 1}},
		Properties: &api.SecurityFindingProperties{
			Lycaon: &api.SecurityFindingLycaonProperties{Kind: api.FindingKindSCA, Advisory: adv("GHSA-1111", "CVE-2021-1")},
		},
	}
	second := api.SecurityFinding{
		RuleID:    "OSV-1",
		Tool:      api.ToolDescriptor{DriverID: "osv"},
		Locations: []api.SecurityFindingLocation{{URI: "package-lock.json", StartLine: 1}},
		Properties: &api.SecurityFindingProperties{
			Lycaon: &api.SecurityFindingLycaonProperties{Kind: api.FindingKindSCA, Advisory: adv("CVE-2021-1", "GHSA-1111")},
		},
	}
	second = scanfindings.SetHintCode(second, "SCAN_HINT_SHARED")
	merged := scanfindings.MergeByAdvisory([]api.SecurityFinding{first, second})
	if len(merged) != 1 {
		t.Fatalf("merged len = %d, want 1", len(merged))
	}
	if merged[0].Properties == nil || merged[0].Properties.Lycaon == nil || merged[0].Properties.Lycaon.HintCode != "SCAN_HINT_SHARED" {
		t.Fatalf("merged HintCode = %+v, want SCAN_HINT_SHARED", merged[0].Properties)
	}
}

func TestScopedScanListFindsOlderVisibleScansAndOmitsFindings(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "toolapi-scoped-list.db")
	store := scanbase.NewSQLStore(sqlDB)
	coord := scanbase.NewCoordinator(store, nil, nil)
	dir := t.TempDir()
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical dir", err)

	seedScan := func(passID, incarnation, scanID string, order int64, createdAt time.Time, findings ...api.SecurityFinding) {
		t.Helper()
		rec := api.CodeScan{
			ID:               scanID,
			CanonicalPath:    canonical,
			Categories:       []api.ScanCategory{api.ScanCategorySAST},
			ScannerID:        "lycaon-sast",
			AssessmentID:     passID,
			TargetKind:       api.ScanTargetFull,
			SourceSnapshotID: "snap-" + scanID,
			ScanExecutionEvidence: api.ScanExecutionEvidence{
				SourceCaptureQuality: "exact",
				SourceAdmissionMode:  "scope",
				FingerprintScheme:    api.ScanFingerprintScheme,
				ExecutionFingerprint: "test-exec",
			},
			Status:    api.CodeScanStatusPending,
			CreatedAt: createdAt,
			Trigger:   api.ScanTriggerManual,
		}
		testutil.FailErr(t, "insert "+scanID, store.Runs.Insert(t.Context(), rec, nil, ""))
		claimed, err := store.Runs.ClaimNext(t.Context())
		testutil.FailErr(t, "claim "+scanID, err)
		_, err = store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{
			FindingsCount: len(findings),
			Findings:      findings,
		})
		testutil.FailErr(t, "complete "+scanID, err)
		testutil.FailErr(t, "ingest "+scanID, store.Findings.SaveIngest(t.Context(), scanID, evidence.Record{
			GateVerdict: string(evidence.GateVerdictPassed),
			Artifacts: map[string]any{
				"findings":        findings,
				"guidance":        []api.ScanGuidanceSummary{},
				"findings_count":  len(findings),
				"findings_stored": len(findings),
			},
		}))
		testutil.FailErr(t, "pass "+passID, store.FullPasses.InsertFullPass(t.Context(), scanbase.FullPassDraft{
			ID:            passID,
			CanonicalPath: canonical,
			Scanners:      []string{"lycaon-sast"},
			Trigger:       api.ScanTriggerManual,
			RequestedAt:   createdAt,
			StartOrder:    order,
			RequiredRoots: []scanbase.RequiredRoot{{
				ProjectID:     "proj-1",
				RootID:        "r1",
				Incarnation:   incarnation,
				CanonicalPath: canonical,
				Scanners:      []string{"lycaon-sast"},
			}},
		}))
		ts := createdAt.UTC().Format(time.RFC3339)
		_, err = sqlDB.ExecContext(t.Context(), `
			INSERT OR IGNORE INTO security_assessments (
				id, canonical_path, source_snapshot_id, required_scanners_json, is_complete,
				target_kind, target_paths_json, deleted_paths_json, trigger, created_at
			) VALUES (?, ?, ?, '["lycaon-sast"]', 1, 'full', '[]', '[]', 'manual', ?)`, passID, canonical, "snap-"+scanID, ts)
		testutil.FailErr(t, "assessment "+passID, err)
		_, err = sqlDB.ExecContext(t.Context(),
			`INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES (?, ?, ?)`, passID, scanID, ts)
		testutil.FailErr(t, "bind "+scanID, err)
	}

	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	seedScan("pass-old-vis", "inc-1", "scan-old-vis", 1, base, findingstest.Finding("rule-vis", api.FindingLevelHigh, "", "pkg/a.go", 1))
	seedScan("pass-mid-hid", "inc-2", "scan-mid-hid", 2, base.Add(time.Minute))
	seedScan("pass-new-hid", "inc-2", "scan-new-hid", 3, base.Add(2*time.Minute))

	views := ResultViews{
		Reads:      store.Reads,
		FullPasses: store.FullPasses,
		ResolveScope: func(_ context.Context, _ tools.ToolContext) (CallerScope, error) {
			return CallerScope{
				Enforced:  true,
				ProjectID: "proj-1",
				Folders: []AuthorizedFolder{{
					RootID:        "r1",
					Incarnation:   "inc-1",
					CanonicalPath: canonical,
					Inventory: scanfindings.InventoryScope{
						RootPath:   canonical,
						Restricted: true,
						Readable:   func(rel string) bool { return strings.HasPrefix(rel, "pkg/") },
					},
				}},
			}, nil
		},
	}

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: dir, IsPrimary: true}}, ActiveRootID: "r1"},
	}

	raw, err := views.runScanList(t.Context(), map[string]any{"limit": 1}, tctx, coord)
	testutil.FailErr(t, "runScanList scoped limit=1", err)
	var resp struct {
		Scans []api.CodeScan `json:"scans"`
	}
	testutil.FailErr(t, "unmarshal list response", json.Unmarshal([]byte(raw), &resp))
	if len(resp.Scans) != 1 || resp.Scans[0].ID != "scan-old-vis" {
		t.Fatalf("scoped scan_list(limit=1) = %+v, want [scan-old-vis]", resp.Scans)
	}
	if len(resp.Scans[0].Findings) != 0 {
		t.Fatalf("scoped scan_list returned %d full findings, want summary without findings", len(resp.Scans[0].Findings))
	}
}

func TestScanPackUnknownStoredCountIsNotZero(t *testing.T) {
	dir := t.TempDir()
	unknownScan := &api.CodeScan{
		ID:             "scan-unknown-stored",
		CanonicalPath:  dir,
		ScannerID:      "lycaon-sast",
		Status:         api.CodeScanStatusComplete,
		CoverageStatus: api.ScanCoverageComplete,
		FindingSetID:   "fs-unknown",
		ScanFindingCounts: api.ScanFindingCounts{
			FindingsCount:  0,
			FindingsStored: nil,
		},
	}
	zeroScan := &api.CodeScan{
		ID:             "scan-known-zero",
		CanonicalPath:  dir,
		ScannerID:      "lycaon-sast",
		Status:         api.CodeScanStatusComplete,
		CoverageStatus: api.ScanCoverageComplete,
		FindingSetID:   "fs-zero",
		ScanFindingCounts: api.ScanFindingCounts{
			FindingsCount:  0,
			FindingsStored: new(0),
		},
	}

	for _, mode := range []struct {
		name  string
		scope CallerScope
	}{
		{name: "unscoped"},
		{
			name: "scoped_unrestricted",
			scope: CallerScope{
				Enforced:  true,
				ProjectID: "proj-1",
				Folders: []AuthorizedFolder{{
					RootID:        "r1",
					CanonicalPath: dir,
					Inventory:     scanfindings.InventoryScope{RootPath: dir},
				}},
			},
		},
	} {
		t.Run(mode.name, func(t *testing.T) {
			views := ResultViews{}
			unknownPass := scanbase.FullPass{
				ID:            "pass-unknown",
				CanonicalPath: dir,
				Members: []scanbase.FullPassMember{{
					CanonicalPath: dir,
					ScannerID:     "lycaon-sast",
					Phase:         api.FullPassMemberStarted,
					Scan:          unknownScan,
				}},
			}
			rawUnknown, err := views.FullPassReceipt(t.Context(), unknownPass, ReceiptOptions{
				scope:     mode.scope,
				scanPaths: map[string][]string{unknownScan.ID: nil},
			})
			testutil.FailErr(t, "FullPassReceipt unknown", err)
			var gotUnknown ScanPackToolResult
			testutil.FailErr(t, "unmarshal unknown", json.Unmarshal([]byte(rawUnknown), &gotUnknown))
			if !gotUnknown.DetailsUnavailable || gotUnknown.Message != "" {
				t.Fatalf("unknown stored count receipt = DetailsUnavailable:%v Message:%q, want DetailsUnavailable=true Message=\"\"", gotUnknown.DetailsUnavailable, gotUnknown.Message)
			}

			zeroPass := scanbase.FullPass{
				ID:            "pass-zero",
				CanonicalPath: dir,
				Members: []scanbase.FullPassMember{{
					CanonicalPath: dir,
					ScannerID:     "lycaon-sast",
					Phase:         api.FullPassMemberStarted,
					Scan:          zeroScan,
				}},
			}
			rawZero, err := views.FullPassReceipt(t.Context(), zeroPass, ReceiptOptions{
				scope:     mode.scope,
				scanPaths: map[string][]string{zeroScan.ID: nil},
			})
			testutil.FailErr(t, "FullPassReceipt zero", err)
			var gotZero ScanPackToolResult
			testutil.FailErr(t, "unmarshal zero", json.Unmarshal([]byte(rawZero), &gotZero))
			if gotZero.DetailsUnavailable || gotZero.Message != "scan complete with zero findings" {
				t.Fatalf("known zero receipt = DetailsUnavailable:%v Message:%q, want DetailsUnavailable=false zero message", gotZero.DetailsUnavailable, gotZero.Message)
			}
		})
	}
}
