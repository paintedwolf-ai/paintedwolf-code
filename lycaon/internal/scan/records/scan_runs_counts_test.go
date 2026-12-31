package records_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/pkg/api"
)

type hydrateRecordingPassStore struct {
	*scanbase.FullPassStore
	hydrateCalls []bool
}

func (h *hydrateRecordingPassStore) OpenReadSession(ctx context.Context) (scanrecords.PassReadSession, error) {
	view, err := h.OpenReadView(ctx)
	if err != nil {
		return nil, err
	}
	return &hydrateRecordingSession{PassReadView: view, store: h}, nil
}

type hydrateRecordingSession struct {
	*scanbase.PassReadView
	store *hydrateRecordingPassStore
}

func (s *hydrateRecordingSession) ScopedScans(ctx context.Context, projectID, rootID, incarnation, canonicalPath string, limit int, hydrateFindings bool) ([]api.CodeScan, bool, error) {
	s.store.hydrateCalls = append(s.store.hydrateCalls, hydrateFindings)
	return s.PassReadView.ScopedScans(ctx, projectID, rootID, incarnation, canonicalPath, limit, hydrateFindings)
}

func seedScanWithFindings(
	t *testing.T,
	ctx context.Context,
	sqlStore *scanbase.SQLStore,
	scanID, assessmentID, canonicalPath, scannerID string,
	targetKind api.ScanTargetKind,
	targetPaths []string,
	baseSnapshotID string,
	findings []api.SecurityFinding,
	merged int,
	createdAt time.Time,
) {
	t.Helper()
	rec := api.CodeScan{
		ID:               scanID,
		AssessmentID:     assessmentID,
		CanonicalPath:    canonicalPath,
		SourceSnapshotID: "snap-" + scanID,
		ScannerID:        scannerID,
		Categories:       []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity},
		Status:           api.CodeScanStatusPending,
		Trigger:          api.ScanTriggerManual,
		TargetKind:       targetKind,
		TargetPaths:      targetPaths,
		ScanExecutionEvidence: api.ScanExecutionEvidence{
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion:         "v1",
				ScannerID:             scannerID,
				Engine:                "test",
				Driver:                "test",
				ScopeKind:             string(scancatalog.ScopeSourceDriver),
				DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme:     api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64),
			FingerprintScheme:    api.ScanFingerprintScheme,
			SourceCaptureQuality: "exact",
			SourceAdmissionMode:  string(sourcesnapshot.AdmissionScope),
		},
		CreatedAt: createdAt,
	}
	testutil.FailErr(t, "insert "+scanID, sqlStore.Runs.Insert(ctx, rec, targetPaths, baseSnapshotID))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim "+scanID, err)
	if claimed == nil || claimed.ID != scanID {
		t.Fatalf("claimed scan = %+v, want %s", claimed, scanID)
	}
	res := &scanoutput.Result{
		FindingsCount: len(findings),
		Findings:      findings,
	}
	won, err := sqlStore.Runs.MarkComplete(ctx, claimed, res)
	testutil.FailErr(t, "complete "+scanID, err)
	if !won {
		t.Fatalf("MarkComplete lost for %s", scanID)
	}
	testutil.FailErr(t, "save ingest "+scanID, sqlStore.Findings.SaveIngest(ctx, scanID, evidence.Record{
		Artifacts: map[string]any{
			"findings":        findings,
			"findings_count":  len(findings),
			"findings_stored": len(findings),
			"findings_merged": merged,
		},
	}))
}

func scanRunsAllColumnsSQL(where string) string {
	cols := []string{
		"scan_id", "pass_id", "scanner", "root_id", "canonical_path", "state",
		"coverage_state", "fingerprint_scheme", "target_kind", "target_paths",
		"deleted_paths", "categories", "scan_scope", "finding_set_id",
		"execution_fingerprint", "source_capture_quality", "source_admission_mode",
		"COALESCE(CAST(findings_stored AS TEXT), '<NULL>')",
		"COALESCE(CAST(findings_merged AS TEXT), '<NULL>')",
		"failure_code", "error", "head_sha", "source_snapshot_id",
		"replacement_scan_id", "workflow_run_id", "delegation_id", "session_id",
		"trigger", "detail_pruned_at", "long_running_at", "created_at",
		"started_at", "completed_at",
	}
	sql := "SELECT " + strings.Join(cols, ", ") + " FROM scan_runs"
	if where != "" {
		sql += " WHERE " + where
	}
	return sql + " ORDER BY scan_id"
}

func rowByFirstField(output, wantID string) string {
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if strings.HasPrefix(line, wantID+"|") {
			return line
		}
	}
	return ""
}

func hasGapReason(coverage []recordrelations.CoverageEntry, reason recordrelations.IncompleteReason) bool {
	for _, c := range coverage {
		if c.Reason == reason {
			return true
		}
	}
	return false
}

// TestScanRunsStoredCountsConsistentAndScoped verifies that:
//  1. A partial scan with a carried-over finding reports identical scan_runs
//     columns with and without a scan_id filter, and zero findings report 0
//     rather than NULL.
//  2. A reader limited to pkg/ gets consistent narrowed counts across list
//     scan_runs, single scan_runs, and scan_totals for both kept and pruned
//     scans, without leaking hidden finding counts or hydrating findings on
//     lists that do not read findings_stored.
func TestScanRunsStoredCountsConsistentAndScoped(t *testing.T) {
	ctx := t.Context()
	store, sqlStore, coord := openRealScanRecordsStore(t)
	t0 := time.Date(2026, 12, 22, 3, 0, 0, 0, time.UTC)
	const (
		rootPath  = "/repo/counts"
		projectID = "proj-counts"
		rootID    = "root-counts"
	)

	// Base full scan finds one issue in private/secret.go.
	privateFinding := api.SecurityFinding{
		RuleID:       "rule.secret",
		Level:        api.FindingLevelCritical,
		Message:      "secret finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-secret"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "private/secret.go", StartLine: 5}},
	}
	seedScanWithFindings(t, ctx, sqlStore, "scan-base", "pass-base", rootPath, "opengrep",
		api.ScanTargetFull, nil, "", []api.SecurityFinding{privateFinding}, 0, t0)

	// Partial scan targets pkg/a.go and finds one issue there; private/secret.go
	// is carried over from scan-base so the stored finding set holds 2 findings
	// while this scan's ingest holds 1.
	pkgFinding := api.SecurityFinding{
		RuleID:       "rule.pkg",
		Level:        api.FindingLevelHigh,
		Message:      "pkg finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-pkg"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 10}},
	}
	seedScanWithFindings(t, ctx, sqlStore, "scan-part", "pass-part", rootPath, "opengrep",
		api.ScanTargetPaths, []string{"pkg/a.go"}, "snap-scan-base", []api.SecurityFinding{pkgFinding}, 0, t0.Add(time.Minute))

	// Zero-finding complete scan for another scanner.
	seedScanWithFindings(t, ctx, sqlStore, "scan-zero", "assess-zero", rootPath, "gitleaks",
		api.ScanTargetFull, nil, "", nil, 0, t0.Add(2*time.Minute))

	// Standalone scan outside any pass (eligible for scan_detail retention
	// pruning because it has no assessment_scan_bindings row).
	seedScanWithFindings(t, ctx, sqlStore, "scan-unbound", "assess-unbound", rootPath, "semgrep",
		api.ScanTargetFull, nil, "", []api.SecurityFinding{pkgFinding, privateFinding}, 0, t0.Add(3*time.Minute))

	reqRoots := []scanbase.RequiredRoot{{
		RootID: rootID, Incarnation: "inc-1", ProjectID: projectID, CanonicalPath: rootPath,
	}}
	testutil.FailErr(t, "insert pass-base", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-base", CanonicalPath: rootPath, Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	bindScanToPass(t, ctx, store, "pass-base", rootPath, "scan-base", t0)

	testutil.FailErr(t, "insert pass-part", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-part", CanonicalPath: rootPath, Scanners: []string{"opengrep", "gitleaks"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0.Add(time.Minute), RequiredRoots: reqRoots, StartOrder: 2,
	}))
	bindScanToPass(t, ctx, store, "pass-part", rootPath, "scan-part", t0.Add(time.Minute))
	bindScanToPass(t, ctx, store, "pass-part", rootPath, "scan-zero", t0.Add(2*time.Minute))

	passes := &hydrateRecordingPassStore{FullPassStore: sqlStore.FullPasses}
	prov := &scanrecords.Provider{Coordinator: coord, Passes: passes}

	bindFor := func(readable scanrecords.Readable) *recordrelations.Readers {
		readers := &recordrelations.Readers{}
		prov.BindRoot(readers, scanrecords.RootScope{
			ProjectID:       projectID,
			RootID:          rootID,
			RootIncarnation: "inc-1",
			CanonicalPath:   rootPath,
			Audience:        "coord",
			Readable:        readable,
		}, "sess-counts")
		return readers
	}

	unlimited := bindFor(allPaths)
	pkgOnly := bindFor(func(context.Context) (scanfindings.PathScope, error) {
		return scanfindings.PathScope{
			Readable:   func(rel string) bool { return strings.HasPrefix(rel, "pkg/") },
			Restricted: true,
		}, nil
	})

	t.Run("unlimited list equals single for carried-over and zero findings", func(t *testing.T) {
		assertUnlimitedScanRunsCounts(t, ctx, unlimited)
	})
	t.Run("limited reader kept scans agree across list single and totals", func(t *testing.T) {
		assertLimitedKeptScanCounts(t, ctx, passes, pkgOnly)
	})

	// Prune scan-unbound (a retention-eligible scan outside any pass) in SQLite
	// and verify unlimited vs limited readers.
	prunedAt := t0.Add(2 * time.Hour).UTC().Format(time.RFC3339)
	_, err := store.ExecContext(ctx, `UPDATE code_scans SET result_json=NULL,ingest_json=NULL,guidance_json=NULL,source_snapshot_id='' WHERE id=?`, "scan-unbound")
	testutil.FailErr(t, "clear scan detail columns", err)
	_, err = store.ExecContext(ctx, `DELETE FROM scan_finding_sets WHERE scan_id=?`, "scan-unbound")
	testutil.FailErr(t, "delete finding set", err)
	_, err = store.ExecContext(ctx, `INSERT INTO history_pruned_bodies(class,owner_id,project_id,pruned_at,reason) VALUES('scan_detail',?,?,?,'retention_policy')`, "scan-unbound", projectID, prunedAt)
	testutil.FailErr(t, "insert pruned marker", err)

	t.Run("pruned scan agrees for unlimited and hides counts for limited reader", func(t *testing.T) {
		assertPrunedScanCounts(t, ctx, unlimited, pkgOnly)
	})
}

func assertUnlimitedScanRunsCounts(t *testing.T, ctx context.Context, unlimited *recordrelations.Readers) {
	t.Helper()
	listOut, _, err := recordtest.Query(ctx, unlimited, false, scanRunsAllColumnsSQL(""))
	testutil.FailErr(t, "unlimited list", err)
	for _, tc := range []struct {
		scanID     string
		wantStored string
		wantMerged string
	}{
		{"scan-part", "2", "0"},
		{"scan-zero", "0", "0"},
	} {
		singleOut, _, err := recordtest.Query(ctx, unlimited, false, scanRunsAllColumnsSQL(fmt.Sprintf("scan_id = '%s'", tc.scanID)))
		testutil.FailErr(t, "unlimited single "+tc.scanID, err)
		listRow := rowByFirstField(listOut, tc.scanID)
		if listRow == "" {
			t.Fatalf("scan %s missing from list:\n%s", tc.scanID, listOut)
		}
		if listRow != singleOut {
			t.Errorf("%s list vs single mismatch:\nlist:   %s\nsingle: %s", tc.scanID, listRow, singleOut)
		}
		fields := strings.Split(singleOut, "|")
		if fields[17] != tc.wantStored || fields[18] != tc.wantMerged {
			t.Errorf("%s findings_stored=%s findings_merged=%s, want %s and %s",
				tc.scanID, fields[17], fields[18], tc.wantStored, tc.wantMerged)
		}
	}
}

func assertLimitedKeptScanCounts(t *testing.T, ctx context.Context, passes *hydrateRecordingPassStore, pkgOnly *recordrelations.Readers) {
	t.Helper()
	passes.hydrateCalls = nil
	_, _, err := recordtest.Query(ctx, pkgOnly, false, "SELECT scan_id, state FROM scan_runs ORDER BY scan_id")
	testutil.FailErr(t, "limited list without counts", err)
	if len(passes.hydrateCalls) != 1 || passes.hydrateCalls[0] {
		t.Errorf("hydrateCalls without findings_stored = %v, want [false]", passes.hydrateCalls)
	}

	listCountsSQL := "SELECT scan_id, COALESCE(CAST(findings_stored AS TEXT), '<NULL>'), COALESCE(CAST(findings_merged AS TEXT), '<NULL>') FROM scan_runs ORDER BY scan_id"
	listOut, listRes, err := recordtest.Query(ctx, pkgOnly, false, listCountsSQL)
	testutil.FailErr(t, "limited list counts", err)
	if !hasGapReason(listRes.Coverage, recordrelations.ReasonWithheld) {
		t.Errorf("limited list coverage = %+v, want withheld", listRes.Coverage)
	}

	singleSQL := "SELECT scan_id, COALESCE(CAST(findings_stored AS TEXT), '<NULL>'), COALESCE(CAST(findings_merged AS TEXT), '<NULL>') FROM scan_runs WHERE scan_id = 'scan-part'"
	singleOut, singleRes, err := recordtest.Query(ctx, pkgOnly, false, singleSQL)
	testutil.FailErr(t, "limited single scan-part", err)
	if !hasGapReason(singleRes.Coverage, recordrelations.ReasonWithheld) {
		t.Errorf("limited single coverage = %+v, want withheld", singleRes.Coverage)
	}
	if got := rowByFirstField(listOut, "scan-part"); got != "scan-part|1|<NULL>" || singleOut != "scan-part|1|<NULL>" {
		t.Errorf("limited scan-part list=%q single=%q, want scan-part|1|<NULL>", got, singleOut)
	}

	totalsOut, totalsRes, err := recordtest.Query(ctx, pkgOnly, false,
		"SELECT COALESCE(SUM(finding_count), 0), MIN(scope_complete), MAX(withheld), MAX(is_subtotal) FROM scan_totals('scan-part') WHERE finding_count > 0")
	testutil.FailErr(t, "limited totals scan-part", err)
	if totalsOut != "1|0|1|1" {
		t.Errorf("limited totals scan-part = %q, want 1|0|1|1", totalsOut)
	}
	if !hasGapReason(totalsRes.Coverage, recordrelations.ReasonWithheld) {
		t.Errorf("limited totals coverage = %+v, want withheld", totalsRes.Coverage)
	}

	// Zero-finding scan: limited reader sees 0 stored (not NULL), NULL merged.
	if got := rowByFirstField(listOut, "scan-zero"); got != "scan-zero|0|<NULL>" {
		t.Errorf("limited list scan-zero = %q, want scan-zero|0|<NULL>", got)
	}
}

func assertPrunedScanCounts(t *testing.T, ctx context.Context, unlimited, pkgOnly *recordrelations.Readers) {
	t.Helper()
	// Unlimited reader still sees 2 stored in list, single, and totals.
	unlimList, _, err := recordtest.Query(ctx, unlimited, false, scanRunsAllColumnsSQL(""))
	testutil.FailErr(t, "unlimited pruned list", err)
	unlimSingle, _, err := recordtest.Query(ctx, unlimited, false, scanRunsAllColumnsSQL("scan_id = 'scan-unbound'"))
	testutil.FailErr(t, "unlimited pruned single", err)
	if got := rowByFirstField(unlimList, "scan-unbound"); got != unlimSingle {
		t.Errorf("unlimited pruned list vs single mismatch:\nlist:   %s\nsingle: %s", got, unlimSingle)
	}
	if fields := strings.Split(unlimSingle, "|"); fields[17] != "2" {
		t.Errorf("unlimited pruned findings_stored = %s, want 2", fields[17])
	}
	unlimTotals, unlimTotRes, err := recordtest.Query(ctx, unlimited, false,
		"SELECT SUM(finding_count), MIN(scope_complete), MAX(is_subtotal) FROM scan_totals('scan-unbound') WHERE finding_count > 0")
	testutil.FailErr(t, "unlimited pruned totals", err)
	if unlimTotals != "2|0|1" || !hasGapReason(unlimTotRes.Coverage, recordrelations.ReasonNotRetained) {
		t.Errorf("unlimited pruned totals = %q coverage=%+v, want 2|0|1 with not_retained", unlimTotals, unlimTotRes.Coverage)
	}

	// Limited reader (pkg/): counts are unknown (NULL in scan_runs, 0 rows > 0 in scan_totals) with not_retained.
	limList, limListRes, err := recordtest.Query(ctx, pkgOnly, false,
		"SELECT scan_id, COALESCE(CAST(findings_stored AS TEXT), '<NULL>'), COALESCE(CAST(findings_merged AS TEXT), '<NULL>') FROM scan_runs ORDER BY scan_id")
	testutil.FailErr(t, "limited pruned list", err)
	limSingle, limSingleRes, err := recordtest.Query(ctx, pkgOnly, false,
		"SELECT scan_id, COALESCE(CAST(findings_stored AS TEXT), '<NULL>'), COALESCE(CAST(findings_merged AS TEXT), '<NULL>') FROM scan_runs WHERE scan_id = 'scan-unbound'")
	testutil.FailErr(t, "limited pruned single", err)
	if got := rowByFirstField(limList, "scan-unbound"); got != "scan-unbound|<NULL>|<NULL>" || limSingle != "scan-unbound|<NULL>|<NULL>" {
		t.Errorf("limited pruned scan-unbound list=%q single=%q, want scan-unbound|<NULL>|<NULL>", got, limSingle)
	}
	if !hasGapReason(limListRes.Coverage, recordrelations.ReasonNotRetained) {
		t.Errorf("limited pruned list coverage = %+v, want not_retained", limListRes.Coverage)
	}
	if !hasGapReason(limSingleRes.Coverage, recordrelations.ReasonNotRetained) {
		t.Errorf("limited pruned single coverage = %+v, want not_retained", limSingleRes.Coverage)
	}

	limTotals, limTotRes, err := recordtest.Query(ctx, pkgOnly, false,
		"SELECT finding_count FROM scan_totals('scan-unbound') WHERE finding_count > 0")
	testutil.FailErr(t, "limited pruned totals", err)
	if limTotals != "" {
		t.Errorf("limited pruned scan_totals leaked finding_count rows:\n%s", limTotals)
	}
	if !hasGapReason(limTotRes.Coverage, recordrelations.ReasonNotRetained) {
		t.Errorf("limited pruned totals coverage = %+v, want not_retained", limTotRes.Coverage)
	}
}
