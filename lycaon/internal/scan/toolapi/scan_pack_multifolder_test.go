package toolapi_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedTwoFolderPass(t *testing.T, store *scanbase.SQLStore, passID, dirA, dirB string, scanIDA, scanIDB string, findingsA, findingsB []api.SecurityFinding, uncoveredB bool) {
	t.Helper()
	ctx := t.Context()
	const scannerID = "lycaon-sast"
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

	rootB := scanbase.RequiredRoot{
		RootID: "root-b", Incarnation: "inc-b", ProjectID: "proj-1", CanonicalPath: dirB, Scanners: []string{scannerID},
	}
	if uncoveredB {
		rootB.Scanners = []string{}
		rootB.MissingCategories = []api.ScanCategory{api.ScanCategorySAST}
	}
	testutil.FailErr(t, "InsertFullPass", store.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID:            passID,
		CanonicalPath: dirA,
		Scanners:      []string{scannerID},
		Trigger:       api.ScanTriggerPhaseEnter,
		RequestedAt:   t0,
		RequiredRoots: []scanbase.RequiredRoot{
			{RootID: "root-a", Incarnation: "inc-a", ProjectID: "proj-1", CanonicalPath: dirA, Scanners: []string{scannerID}},
			rootB,
		},
		StartOrder: 1,
	}))
	testutil.FailErr(t, "MarkFullPassStarted", store.FullPasses.MarkFullPassStarted(ctx, passID, t0.Add(time.Second)))
	_, err := store.Runs.EnsureAssessment(ctx, scanbase.AssessmentDraft{
		ID:               passID,
		CanonicalPath:    dirA,
		SourceSnapshotID: "snap-" + scanIDA,
		RequiredScanners: []string{scannerID},
		Target:           scanbase.TargetSelection{Kind: api.ScanTargetFull},
		Trigger:          api.ScanTriggerPhaseEnter,
	})
	testutil.FailErr(t, "EnsureAssessment", err)

	seedCompareScanWithID(t, store, scanIDA, dirA, findingsA...)
	_, err = store.DB().ExecContext(ctx,
		`INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES (?, ?, ?)`,
		passID, scanIDA, t0.Add(time.Second).Format(time.RFC3339),
	)
	testutil.FailErr(t, "bind assessment scan A", err)
	testutil.FailErr(t, "BindFullPassScan A", store.FullPasses.BindFullPassScan(ctx, passID, scanIDA))
	if !uncoveredB && scanIDB != "" {
		seedCompareScanWithID(t, store, scanIDB, dirB, findingsB...)
		_, err = store.DB().ExecContext(ctx,
			`INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES (?, ?, ?)`,
			passID, scanIDB, t0.Add(time.Second).Format(time.RFC3339),
		)
		testutil.FailErr(t, "bind assessment scan B", err)
		testutil.FailErr(t, "BindFullPassScan B", store.FullPasses.BindFullPassScan(ctx, passID, scanIDB))
	}
}

func TestTwoFolderFullPassReceiptAndScanQuery(t *testing.T) {
	t.Run("both_folders_scanned_with_same_filename_findings", func(t *testing.T) {
		ctx := t.Context()
		reg, _, store, dirA := registerNativeScanTools(t)
		dirB, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirB", err)
		tctx := scanToolContext("sess-1", dirA)

		findingA := findingstest.Finding("r.sql", api.FindingLevelHigh, "sql injection in A", "app.go", 12)
		findingB := findingstest.Finding("r.sql", api.FindingLevelHigh, "sql injection in B", "app.go", 12)
		seedTwoFolderPass(t, store, "pass-two-findings", dirA, dirB, "scan-a", "scan-b", []api.SecurityFinding{findingA}, []api.SecurityFinding{findingB}, false)

		raw, err := reg.Run(ctx, "scan_summary", map[string]any{"pass_id": "pass-two-findings", "view": "full"}, tctx)
		testutil.FailErr(t, "scan_summary two folders", err)

		var got map[string]any
		testutil.FailErr(t, "unmarshal receipt", json.Unmarshal([]byte(raw), &got))
		if got["status"] != string(api.CodeScanStatusComplete) {
			t.Fatalf("status = %v, want %q (receipt=%s)", got["status"], api.CodeScanStatusComplete, raw)
		}
		if got["coverage_status"] != string(api.ScanCoverageComplete) {
			t.Fatalf("coverage_status = %v, want %q", got["coverage_status"], api.ScanCoverageComplete)
		}
		if fs, _ := got["findings_stored"].(float64); int(fs) != 2 {
			t.Fatalf("findings_stored = %v, want 2 (findings across folders must not merge)", got["findings_stored"])
		}

		perScan, _ := got["per_scan"].([]any)
		if len(perScan) != 2 {
			t.Fatalf("per_scan len = %d, want 2", len(perScan))
		}
		perScanRoots := map[string]bool{}
		for _, item := range perScan {
			row, _ := item.(map[string]any)
			rid, _ := row["root_id"].(string)
			perScanRoots[rid] = true
		}
		if !perScanRoots["root-a"] || !perScanRoots["root-b"] {
			t.Fatalf("per_scan root_ids = %v, want both root-a and root-b (receipt=%s)", perScanRoots, raw)
		}

		findings, _ := got["findings"].([]any)
		if len(findings) != 2 {
			t.Fatalf("findings len = %d, want 2 (receipt=%s)", len(findings), raw)
		}
		findingRoots := map[string]bool{}
		for _, item := range findings {
			f, _ := item.(map[string]any)
			rid, _ := f["root_id"].(string)
			findingRoots[rid] = true
		}
		if !findingRoots["root-a"] || !findingRoots["root-b"] {
			t.Fatalf("finding root_ids = %v, want both root-a and root-b (receipt=%s)", findingRoots, raw)
		}

		// scan_query with scan_ids from both folders must also succeed without merging across folders.
		for _, dedupe := range []bool{false, true} {
			qRaw, err := reg.Run(ctx, "scan_query", map[string]any{"scan_ids": []any{"scan-a", "scan-b"}, "dedupe": dedupe}, tctx)
			testutil.FailErr(t, "scan_query two folders", err)
			var qGot map[string]any
			testutil.FailErr(t, "unmarshal query", json.Unmarshal([]byte(qRaw), &qGot))
			if tm, _ := qGot["total_match"].(float64); int(tm) != 2 {
				t.Fatalf("scan_query(dedupe=%t) total_match = %v, want 2 (resp=%s)", dedupe, qGot["total_match"], qRaw)
			}
			qFindings, _ := qGot["findings"].([]any)
			qRoots := map[string]bool{}
			for _, item := range qFindings {
				f, _ := item.(map[string]any)
				rid, _ := f["root_id"].(string)
				qRoots[rid] = true
			}
			if !qRoots["root-a"] || !qRoots["root-b"] {
				t.Fatalf("scan_query(dedupe=%t) finding root_ids = %v, want root-a and root-b (resp=%s)", dedupe, qRoots, qRaw)
			}
		}
	})

	t.Run("both_folders_scanned_without_findings", func(t *testing.T) {
		ctx := t.Context()
		sqlDB := testdbfixture.Open(t, "two-folder-clean.db")
		store := scanbase.NewSQLStore(sqlDB)
		dirA, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirA", err)
		dirB, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirB", err)

		seedTwoFolderPass(t, store, "pass-two-clean", dirA, dirB, "scan-clean-a", "scan-clean-b", nil, nil, false)
		views := scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}
		raw, err := views.SummarizeFullPass(ctx, "pass-two-clean", "", nil)
		testutil.FailErr(t, "SummarizeFullPass two clean folders", err)

		var got map[string]any
		testutil.FailErr(t, "unmarshal receipt", json.Unmarshal([]byte(raw), &got))
		if got["status"] != string(api.CodeScanStatusComplete) || got["coverage_status"] != string(api.ScanCoverageComplete) {
			t.Fatalf("status=%v coverage=%v, want complete/complete (receipt=%s)", got["status"], got["coverage_status"], raw)
		}
		if fc, _ := got["findings_count"].(float64); int(fc) != 0 {
			t.Fatalf("findings_count = %v, want 0", got["findings_count"])
		}
	})

	t.Run("one_folder_scanned_and_one_uncovered", func(t *testing.T) {
		ctx := t.Context()
		sqlDB := testdbfixture.Open(t, "two-folder-one-uncovered.db")
		store := scanbase.NewSQLStore(sqlDB)
		dirA, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirA", err)
		dirB, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirB", err)

		findingA := findingstest.Finding("r.sql", api.FindingLevelHigh, "sql injection in A", "app.go", 12)
		seedTwoFolderPass(t, store, "pass-one-uncovered", dirA, dirB, "scan-only-a", "", []api.SecurityFinding{findingA}, nil, true)
		views := scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}
		raw, err := views.SummarizeFullPass(ctx, "pass-one-uncovered", "full", nil)
		testutil.FailErr(t, "SummarizeFullPass one uncovered", err)

		var got map[string]any
		testutil.FailErr(t, "unmarshal receipt", json.Unmarshal([]byte(raw), &got))
		if got["coverage_status"] != string(api.ScanCoveragePartial) {
			t.Fatalf("coverage_status = %v, want %q", got["coverage_status"], api.ScanCoveragePartial)
		}
		uncovered, _ := got["uncovered_roots"].([]any)
		if len(uncovered) != 1 {
			t.Fatalf("uncovered_roots = %#v, want 1", got["uncovered_roots"])
		}
		uRow, _ := uncovered[0].(map[string]any)
		if uRow["root_id"] != "root-b" {
			t.Fatalf("uncovered root_id = %v, want root-b", uRow["root_id"])
		}
		findings, _ := got["findings"].([]any)
		if len(findings) != 1 || findings[0].(map[string]any)["root_id"] != "root-a" {
			t.Fatalf("findings = %#v, want 1 finding with root_id=root-a", got["findings"])
		}
	})

	t.Run("same_folder_mismatched_snapshot_still_refused", func(t *testing.T) {
		ctx := t.Context()
		reg, _, store, dirA := registerNativeScanTools(t)
		tctx := scanToolContext("sess-1", dirA)

		seedCompareScanWithID(t, store, "scan-snap-1", dirA)
		seedCompareScanWithID(t, store, "scan-snap-2", dirA)
		if _, err := reg.Run(ctx, "scan_query", map[string]any{"scan_ids": []any{"scan-snap-1", "scan-snap-2"}}, tctx); err == nil || !strings.Contains(err.Error(), "source snapshot") {
			t.Fatalf("scan_query mismatched snapshot err = %v, want source snapshot mismatch", err)
		}
	})
}

func TestFullPassReceiptRunningAndMissingWithUncovered(t *testing.T) {
	t.Run("all_started_one_running_has_pending_and_no_coverage", func(t *testing.T) {
		ctx := t.Context()
		sqlDB := testdbfixture.Open(t, "running-pass.db")
		store := scanbase.NewSQLStore(sqlDB)
		dirA, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirA", err)
		t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

		runningScan := api.CodeScan{
			ID: "scan-running", CanonicalPath: dirA, ScannerID: "lycaon-sast",
			Status: api.CodeScanStatusRunning, Trigger: api.ScanTriggerPhaseEnter,
			TargetKind: api.ScanTargetFull, SourceSnapshotID: "snap-1",
			ScanRunClock: api.ScanRunClock{StartedAt: &t0},
		}
		testutil.FailErr(t, "insert running scan", store.Runs.Insert(ctx, runningScan, nil, ""))
		testutil.FailErr(t, "InsertFullPass", store.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
			ID: "pass-running", CanonicalPath: dirA, Scanners: []string{"lycaon-sast"},
			Trigger: api.ScanTriggerPhaseEnter, RequestedAt: t0,
			RequiredRoots: []scanbase.RequiredRoot{
				{RootID: "root-a", Incarnation: "inc-a", ProjectID: "proj-1", CanonicalPath: dirA, Scanners: []string{"lycaon-sast"}},
			},
			StartOrder: 1,
		}))
		testutil.FailErr(t, "MarkFullPassStarted", store.FullPasses.MarkFullPassStarted(ctx, "pass-running", t0.Add(time.Second)))
		_, err = store.Runs.EnsureAssessment(ctx, scanbase.AssessmentDraft{
			ID:               "pass-running",
			CanonicalPath:    dirA,
			SourceSnapshotID: "snap-1",
			RequiredScanners: []string{"lycaon-sast"},
			Target:           scanbase.TargetSelection{Kind: api.ScanTargetFull},
			Trigger:          api.ScanTriggerPhaseEnter,
		})
		testutil.FailErr(t, "EnsureAssessment", err)
		_, err = sqlDB.ExecContext(ctx,
			`INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES (?, ?, ?)`,
			"pass-running", "scan-running", t0.Add(time.Second).Format(time.RFC3339),
		)
		testutil.FailErr(t, "bind assessment running scan", err)
		testutil.FailErr(t, "BindFullPassScan", store.FullPasses.BindFullPassScan(ctx, "pass-running", "scan-running"))

		pass, err := store.FullPasses.FullPass(ctx, "pass-running")
		testutil.FailErr(t, "FullPass", err)

		// Also simulate the scan finishing in the DB between reading pass and building the receipt.
		_, err = sqlDB.ExecContext(ctx, `UPDATE code_scans SET status = 'complete' WHERE id = ?`, "scan-running")
		testutil.FailErr(t, "complete scan after pass read", err)

		views := scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}
		raw, err := views.FullPassReceipt(ctx, *pass, scantoolapi.ReceiptOptions{})
		testutil.FailErr(t, "FullPassReceipt", err)

		var got map[string]any
		testutil.FailErr(t, "unmarshal receipt", json.Unmarshal([]byte(raw), &got))
		if got["status"] != string(api.CodeScanStatusPending) {
			t.Fatalf("status = %v, want %q (receipt=%s)", got["status"], api.CodeScanStatusPending, raw)
		}
		if cov, present := got["coverage_status"]; present && cov != "" {
			t.Fatalf("running pass must not name coverage_status, got %v (receipt=%s)", cov, raw)
		}
	})

	t.Run("missing_scanner_still_names_uncovered_roots", func(t *testing.T) {
		ctx := t.Context()
		sqlDB := testdbfixture.Open(t, "missing-uncovered.db")
		store := scanbase.NewSQLStore(sqlDB)
		dirA, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirA", err)
		dirB, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirB", err)
		t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)

		pass := scanbase.FullPass{
			ID: "pass-missing", CanonicalPath: dirA, Trigger: api.ScanTriggerPhaseEnter, RequestedAt: t0,
			RequiredRoots: []scanbase.RequiredRoot{
				{RootID: "root-a", Incarnation: "inc-a", ProjectID: "proj-1", CanonicalPath: dirA, Scanners: []string{"lycaon-sast"}},
				{RootID: "root-b", Incarnation: "inc-b", ProjectID: "proj-1", CanonicalPath: dirB, Scanners: []string{}, MissingCategories: []api.ScanCategory{api.ScanCategorySAST}},
			},
			Members: []scanbase.FullPassMember{
				{CanonicalPath: dirA, ScannerID: "lycaon-sast", Phase: api.FullPassMemberNotStarted},
			},
		}
		views := scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}
		raw, err := views.FullPassReceipt(ctx, pass, scantoolapi.ReceiptOptions{})
		testutil.FailErr(t, "FullPassReceipt", err)

		var got map[string]any
		testutil.FailErr(t, "unmarshal receipt", json.Unmarshal([]byte(raw), &got))
		if got["status"] != string(api.CodeScanStatusFailed) {
			t.Fatalf("status = %v, want %q", got["status"], api.CodeScanStatusFailed)
		}
		uncovered, _ := got["uncovered_roots"].([]any)
		if len(uncovered) != 1 || uncovered[0].(map[string]any)["root_id"] != "root-b" {
			t.Fatalf("uncovered_roots = %#v, want [root-b] (receipt=%s)", got["uncovered_roots"], raw)
		}
		msg, _ := got["message"].(string)
		if !strings.Contains(msg, "root-b") || !strings.Contains(msg, string(api.ScanCategorySAST)) {
			t.Fatalf("message %q must name root-b and %s", msg, api.ScanCategorySAST)
		}
	})
}

func TestTwoFolderScanQueryPaginationAndCursorScope(t *testing.T) {
	ctx := t.Context()
	reg, _, store, dirA := registerNativeScanTools(t)
	dirB, err := scanbase.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "canonical dirB", err)
	tctx := scanToolContext("sess-1", dirA)

	// Identical findings across both folders (same rule, message, file, line, fingerprint).
	shared := findingstest.Finding("r.sql", api.FindingLevelHigh, "sql injection", "app.go", 12)
	seedTwoFolderPass(t, store, "pass-page", dirA, dirB, "scan-page-a", "scan-page-b", []api.SecurityFinding{shared}, []api.SecurityFinding{shared}, false)

	page1Raw, err := reg.Run(ctx, "scan_query", map[string]any{
		"scan_ids": []any{"scan-page-a", "scan-page-b"},
		"level":    "high",
		"limit":    1,
	}, tctx)
	testutil.FailErr(t, "scan_query page 1", err)
	var page1 map[string]any
	testutil.FailErr(t, "unmarshal page 1", json.Unmarshal([]byte(page1Raw), &page1))
	if tm, _ := page1["total_match"].(float64); int(tm) != 2 {
		t.Fatalf("page 1 total_match = %v, want 2", page1["total_match"])
	}
	if trunc, _ := page1["truncated"].(bool); !trunc {
		t.Fatalf("page 1 truncated = %v, want true", page1["truncated"])
	}
	cursor, _ := page1["next_cursor"].(string)
	if cursor == "" {
		t.Fatalf("page 1 next_cursor is empty (resp=%s)", page1Raw)
	}
	f1, _ := page1["findings"].([]any)
	if len(f1) != 1 || f1[0].(map[string]any)["root_id"] != "root-a" {
		t.Fatalf("page 1 findings = %#v, want 1 finding for root-a", page1["findings"])
	}

	page2Raw, err := reg.Run(ctx, "scan_query", map[string]any{
		"scan_ids": []any{"scan-page-a", "scan-page-b"},
		"level":    "high",
		"limit":    1,
		"cursor":   cursor,
	}, tctx)
	testutil.FailErr(t, "scan_query page 2", err)
	var page2 map[string]any
	testutil.FailErr(t, "unmarshal page 2", json.Unmarshal([]byte(page2Raw), &page2))
	if trunc, _ := page2["truncated"].(bool); trunc {
		t.Fatalf("page 2 truncated = true, want false (resp=%s)", page2Raw)
	}
	f2, _ := page2["findings"].([]any)
	if len(f2) != 1 || f2[0].(map[string]any)["root_id"] != "root-b" {
		t.Fatalf("page 2 findings = %#v, want 1 finding for root-b", page2["findings"])
	}

	// Changing a filter with an existing cursor must fail cursor scope validation.
	if _, err := reg.Run(ctx, "scan_query", map[string]any{
		"scan_ids": []any{"scan-page-a", "scan-page-b"},
		"level":    "medium",
		"limit":    1,
		"cursor":   cursor,
	}, tctx); err == nil {
		t.Fatal("scan_query accepted cursor with mismatched filter scope")
	}
}

func TestScanPackPropagatesRootIDResolutionErrors(t *testing.T) {
	t.Run("required_roots_error_propagates", func(t *testing.T) {
		ctx := t.Context()
		reg, _, store, dirA := registerNativeScanTools(t)
		dirB, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirB", err)
		tctx := scanToolContext("sess-1", dirA)

		seedTwoFolderPass(t, store, "pass-corrupt", dirA, dirB, "scan-corrupt-a", "scan-corrupt-b", nil, nil, false)
		_, err = store.DB().ExecContext(ctx, `UPDATE security_full_passes SET required_roots_json = '[{"root_id":"root-a"}]' WHERE id = ?`, "pass-corrupt")
		testutil.FailErr(t, "corrupt required_roots_json", err)

		if _, err := reg.Run(ctx, "scan_summary", map[string]any{"scan_ids": []any{"scan-corrupt-a", "scan-corrupt-b"}}, tctx); err == nil {
			t.Fatal("scan_summary silently dropped RequiredRootsForPass error")
		}
		if _, err := reg.Run(ctx, "scan_query", map[string]any{"scan_ids": []any{"scan-corrupt-a", "scan-corrupt-b"}}, tctx); err == nil {
			t.Fatal("scan_query silently dropped RequiredRootsForPass error")
		}
	})

	t.Run("pass_ids_for_scan_error_propagates", func(t *testing.T) {
		ctx := t.Context()
		reg, _, store, dirA := registerNativeScanTools(t)
		dirB, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirB", err)
		tctx := scanToolContext("sess-1", dirA)

		seedTwoFolderPass(t, store, "pass-closed", dirA, dirB, "scan-closed-a", "scan-closed-b", nil, nil, false)
		// Remove the pass row so RequiredRootsForPass returns ok=false, forcing
		// ScanFolderRootIDs to call PassIDsForScan, then drop assessment_scan_bindings
		// so PassIDsForScan returns a SQL error.
		_, err = store.DB().ExecContext(ctx, `DELETE FROM security_full_passes WHERE id = ?`, "pass-closed")
		testutil.FailErr(t, "delete full pass", err)
		_, err = store.DB().ExecContext(ctx, `DROP TABLE assessment_scan_bindings`)
		testutil.FailErr(t, "drop assessment_scan_bindings", err)

		if _, err := reg.Run(ctx, "scan_summary", map[string]any{"scan_ids": []any{"scan-closed-a", "scan-closed-b"}}, tctx); err == nil {
			t.Fatal("scan_summary silently dropped PassIDsForScan error")
		}
		if _, err := reg.Run(ctx, "scan_query", map[string]any{"scan_ids": []any{"scan-closed-a", "scan-closed-b"}}, tctx); err == nil {
			t.Fatal("scan_query silently dropped PassIDsForScan error")
		}
	})
}

func TestTwoFolderScanQueryAndReceiptKeepGuidancePerFolder(t *testing.T) {
	ctx := t.Context()
	reg, _, store, dirA := registerNativeScanTools(t)
	dirB, err := scanbase.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "canonical dirB", err)
	tctx := scanToolContext("sess-1", dirA)

	shared := findingstest.Finding("r.sql", api.FindingLevelHigh, "sql injection", "app.go", 12)
	seedTwoFolderPass(t, store, "pass-guid", dirA, dirB, "scan-guid-a", "scan-guid-b", []api.SecurityFinding{shared}, []api.SecurityFinding{shared}, false)

	// Attach distinct folder-specific guidance for the exact same rule, file, and line.
	setGuidance := func(scanID, advice string) {
		t.Helper()
		testutil.FailErr(t, "SaveIngest "+scanID, store.Findings.SaveIngest(ctx, scanID, evidence.Record{
			GateVerdict: string(evidence.GateVerdictPassed),
			Artifacts: map[string]any{
				"guidance": []api.ScanGuidanceSummary{{
					Code: "G1", RuleID: "r.sql", Severity: api.ScanGuidanceSeverityError,
					File: "app.go", Line: 12, Message: advice, Fix: advice,
				}},
			},
		}))
	}
	setGuidance("scan-guid-a", "advice-for-folder-a")
	setGuidance("scan-guid-b", "advice-for-folder-b")

	// Page 1 (limit 1 -> folder A's finding) must return only folder A's advice.
	page1Raw, err := reg.Run(ctx, "scan_query", map[string]any{
		"scan_ids": []any{"scan-guid-a", "scan-guid-b"},
		"limit":    1,
	}, tctx)
	testutil.FailErr(t, "scan_query page 1", err)
	var page1 struct {
		Findings   []scantoolapi.ScanPackFinding `json:"findings"`
		Guidance   []api.ScanGuidanceSummary     `json:"guidance"`
		NextCursor string                        `json:"next_cursor"`
	}
	testutil.FailErr(t, "unmarshal page 1", json.Unmarshal([]byte(page1Raw), &page1))
	if len(page1.Findings) != 1 || page1.Findings[0].RootID != "root-a" {
		t.Fatalf("page 1 findings = %+v, want 1 finding for root-a", page1.Findings)
	}
	if len(page1.Guidance) != 1 || page1.Guidance[0].Fix != "advice-for-folder-a" {
		t.Fatalf("page 1 guidance = %+v, want only advice-for-folder-a", page1.Guidance)
	}

	// Page 2 (limit 1 -> folder B's finding) must return only folder B's advice.
	page2Raw, err := reg.Run(ctx, "scan_query", map[string]any{
		"scan_ids": []any{"scan-guid-a", "scan-guid-b"},
		"limit":    1,
		"cursor":   page1.NextCursor,
	}, tctx)
	testutil.FailErr(t, "scan_query page 2", err)
	var page2 struct {
		Findings []scantoolapi.ScanPackFinding `json:"findings"`
		Guidance []api.ScanGuidanceSummary     `json:"guidance"`
	}
	testutil.FailErr(t, "unmarshal page 2", json.Unmarshal([]byte(page2Raw), &page2))
	if len(page2.Findings) != 1 || page2.Findings[0].RootID != "root-b" {
		t.Fatalf("page 2 findings = %+v, want 1 finding for root-b", page2.Findings)
	}
	if len(page2.Guidance) != 1 || page2.Guidance[0].Fix != "advice-for-folder-b" {
		t.Fatalf("page 2 guidance = %+v, want only advice-for-folder-b", page2.Guidance)
	}

	// scan_summary with pass_id and view=full (FullPassReceipt) must keep both folders' guidance.
	receiptRaw, err := reg.Run(ctx, "scan_summary", map[string]any{
		"pass_id": "pass-guid",
		"view":    "full",
	}, tctx)
	testutil.FailErr(t, "scan_summary full pass", err)
	var receipt scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "unmarshal receipt", json.Unmarshal([]byte(receiptRaw), &receipt))
	if len(receipt.GuidancePreview) != 2 ||
		receipt.GuidancePreview[0].Fix != "advice-for-folder-a" ||
		receipt.GuidancePreview[1].Fix != "advice-for-folder-b" {
		t.Fatalf("FullPassReceipt guidance_preview = %+v, want both folder-a and folder-b advice", receipt.GuidancePreview)
	}
}

func TestScanPackGuidancePreviewDedupsSortsAcrossFoldersAndTagsRootID(t *testing.T) {
	t.Run("multiple_findings_one_rule_gives_one_preview_row", func(t *testing.T) {
		ctx := t.Context()
		reg, _, store, dirA := registerNativeScanTools(t)
		dirB, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirB", err)
		tctx := scanToolContext("sess-1", dirA)

		var findingsA []api.SecurityFinding
		for line := 10; line < 15; line++ {
			findingsA = append(findingsA, findingstest.Finding("r.sql", api.FindingLevelHigh, "sql injection", "app.go", line))
		}
		seedTwoFolderPass(t, store, "pass-dedup", dirA, dirB, "scan-dedup-a", "scan-dedup-b", findingsA, nil, false)
		testutil.FailErr(t, "SaveIngest dedup-a", store.Findings.SaveIngest(ctx, "scan-dedup-a", evidence.Record{
			GateVerdict: string(evidence.GateVerdictPassed),
			Artifacts: map[string]any{
				"guidance": []api.ScanGuidanceSummary{{
					Code: "G1", RuleID: "r.sql", Severity: api.ScanGuidanceSeverityError,
					File: "app.go", Line: 10, Count: 5, Message: "use params", Fix: "use params",
				}},
			},
		}))

		raw, err := reg.Run(ctx, "scan_summary", map[string]any{"pass_id": "pass-dedup"}, tctx)
		testutil.FailErr(t, "scan_summary", err)
		var resp map[string]any
		testutil.FailErr(t, "unmarshal", json.Unmarshal([]byte(raw), &resp))
		preview, _ := resp["guidance_preview"].([]any)
		if len(preview) != 1 {
			t.Fatalf("guidance_preview len = %d, want 1 deduplicated row (got %#v)", len(preview), preview)
		}
		row, _ := preview[0].(map[string]any)
		if row["root_id"] != "root-a" {
			t.Fatalf("guidance_preview[0].root_id = %v, want root-a", row["root_id"])
		}
	})

	t.Run("error_in_second_folder_outranks_twelve_warnings_in_first", func(t *testing.T) {
		ctx := t.Context()
		reg, _, store, dirA := registerNativeScanTools(t)
		dirB, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirB", err)
		tctx := scanToolContext("sess-1", dirA)

		seedTwoFolderPass(t, store, "pass-sev", dirA, dirB, "scan-sev-a", "scan-sev-b", nil, nil, false)
		var warningsA []api.ScanGuidanceSummary
		for i := range 13 {
			warningsA = append(warningsA, api.ScanGuidanceSummary{
				Code: fmt.Sprintf("W%02d", i), RuleID: fmt.Sprintf("r.warn.%02d", i),
				Severity: api.ScanGuidanceSeverityWarning, File: "a.go", Line: i + 1,
				Message: "warning", Fix: "warning",
			})
		}
		testutil.FailErr(t, "SaveIngest sev-a", store.Findings.SaveIngest(ctx, "scan-sev-a", evidence.Record{
			GateVerdict: string(evidence.GateVerdictPassed),
			Artifacts:   map[string]any{"guidance": warningsA},
		}))
		testutil.FailErr(t, "SaveIngest sev-b", store.Findings.SaveIngest(ctx, "scan-sev-b", evidence.Record{
			GateVerdict: string(evidence.GateVerdictPassed),
			Artifacts: map[string]any{
				"guidance": []api.ScanGuidanceSummary{{
					Code: "E01", RuleID: "r.err.01", Severity: api.ScanGuidanceSeverityError,
					File: "b.go", Line: 1, Message: "folder-b error", Fix: "folder-b error",
				}},
			},
		}))

		raw, err := reg.Run(ctx, "scan_summary", map[string]any{"pass_id": "pass-sev"}, tctx)
		testutil.FailErr(t, "scan_summary", err)
		var resp map[string]any
		testutil.FailErr(t, "unmarshal", json.Unmarshal([]byte(raw), &resp))
		preview, _ := resp["guidance_preview"].([]any)
		if len(preview) != 12 {
			t.Fatalf("guidance_preview len = %d, want 12 (got %#v)", len(preview), preview)
		}
		first, _ := preview[0].(map[string]any)
		if first["code"] != "E01" || first["root_id"] != "root-b" {
			t.Fatalf("guidance_preview[0] = %#v, want E01 from root-b ahead of root-a warnings", first)
		}
	})

	t.Run("both_folders_on_one_page_tag_root_id", func(t *testing.T) {
		ctx := t.Context()
		reg, _, store, dirA := registerNativeScanTools(t)
		dirB, err := scanbase.CanonicalPath(t.TempDir())
		testutil.FailErr(t, "canonical dirB", err)
		tctx := scanToolContext("sess-1", dirA)

		shared := findingstest.Finding("r.sql", api.FindingLevelHigh, "sql injection", "app.go", 12)
		seedTwoFolderPass(t, store, "pass-both", dirA, dirB, "scan-both-a", "scan-both-b", []api.SecurityFinding{shared}, []api.SecurityFinding{shared}, false)
		for scanID, advice := range map[string]string{"scan-both-a": "advice-a", "scan-both-b": "advice-b"} {
			testutil.FailErr(t, "SaveIngest "+scanID, store.Findings.SaveIngest(ctx, scanID, evidence.Record{
				GateVerdict: string(evidence.GateVerdictPassed),
				Artifacts: map[string]any{
					"guidance": []api.ScanGuidanceSummary{{
						Code: "G1", RuleID: "r.sql", Severity: api.ScanGuidanceSeverityError,
						File: "app.go", Line: 12, Message: advice, Fix: advice,
					}},
				},
			}))
		}

		raw, err := reg.Run(ctx, "scan_query", map[string]any{
			"scan_ids": []any{"scan-both-a", "scan-both-b"},
			"limit":    10,
		}, tctx)
		testutil.FailErr(t, "scan_query", err)
		var resp map[string]any
		testutil.FailErr(t, "unmarshal", json.Unmarshal([]byte(raw), &resp))
		guidance, _ := resp["guidance"].([]any)
		if len(guidance) != 2 {
			t.Fatalf("guidance len = %d, want 2 (got %#v)", len(guidance), guidance)
		}
		g0, _ := guidance[0].(map[string]any)
		g1, _ := guidance[1].(map[string]any)
		if g0["root_id"] != "root-a" || g0["fix"] != "advice-a" || g1["root_id"] != "root-b" || g1["fix"] != "advice-b" {
			t.Fatalf("guidance rows = %#v, want root-a/advice-a and root-b/advice-b", guidance)
		}
	})
}
