package toolapi_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFullPassReceiptReportsIncompleteCoverageForUncoveredFolder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		findings []api.SecurityFinding
		fullView bool
	}{
		{name: "zero_findings_still_reports_uncovered_folder"},
		{
			name:     "findings_from_scanned_folder_stay_visible_with_gap",
			findings: []api.SecurityFinding{findingstest.Finding("r.high", api.FindingLevelHigh, "sql injection", "a.go", 12)},
			fullView: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sqlDB := testdbfixture.Open(t, "uncovered-pass.db")
			store := scanbase.NewSQLStore(sqlDB)
			dirA, err := scanbase.CanonicalPath(t.TempDir())
			testutil.FailErr(t, "canonical dirA", err)
			dirB, err := scanbase.CanonicalPath(t.TempDir())
			testutil.FailErr(t, "canonical dirB", err)

			scanID := seedCompareScanWithID(t, store, "scan-root-a", dirA, tc.findings...)
			const scannerID = "lycaon-sast"
			t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
			testutil.FailErr(t, "InsertFullPass", store.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
				ID:            "pass-partial",
				CanonicalPath: dirA,
				Scanners:      []string{scannerID},
				Trigger:       api.ScanTriggerPhaseEnter,
				RequestedAt:   t0,
				RequiredRoots: []scanbase.RequiredRoot{
					{RootID: "root-a", Incarnation: "inc-a", ProjectID: "proj-1", CanonicalPath: dirA, Scanners: []string{scannerID}},
					{RootID: "root-b", Incarnation: "inc-b", ProjectID: "proj-1", CanonicalPath: dirB, Scanners: []string{}, MissingCategories: []api.ScanCategory{api.ScanCategorySAST}},
				},
				StartOrder: 1,
			}))
			testutil.FailErr(t, "MarkFullPassStarted", store.FullPasses.MarkFullPassStarted(ctx, "pass-partial", t0.Add(time.Second)))
			_, err = store.Runs.EnsureAssessment(ctx, scanbase.AssessmentDraft{
				ID:               "pass-partial",
				CanonicalPath:    dirA,
				SourceSnapshotID: "snap-scan-root-a",
				RequiredScanners: []string{scannerID},
				Target:           scanbase.TargetSelection{Kind: api.ScanTargetFull},
				Trigger:          api.ScanTriggerPhaseEnter,
			})
			testutil.FailErr(t, "EnsureAssessment", err)
			_, err = sqlDB.ExecContext(ctx,
				`INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES (?, ?, ?)`,
				"pass-partial", scanID, t0.Add(time.Second).Format(time.RFC3339),
			)
			testutil.FailErr(t, "bind assessment scan", err)
			testutil.FailErr(t, "BindFullPassScan", store.FullPasses.BindFullPassScan(ctx, "pass-partial", scanID))

			views := scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}
			view := ""
			if tc.fullView {
				view = "full"
			}
			raw, err := views.SummarizeFullPass(ctx, "pass-partial", view, nil)
			testutil.FailErr(t, "SummarizeFullPass", err)

			var got map[string]any
			testutil.FailErr(t, "unmarshal receipt", json.Unmarshal([]byte(raw), &got))

			if got["coverage_status"] != string(api.ScanCoveragePartial) {
				t.Fatalf("coverage_status = %v, want %q (receipt=%s)", got["coverage_status"], api.ScanCoveragePartial, raw)
			}
			msg, _ := got["message"].(string)
			if strings.Contains(strings.ToLower(msg), "scan complete with zero findings") {
				t.Fatalf("message falsely claims complete with zero findings: %q", msg)
			}
			if !strings.Contains(msg, "root-b") || !strings.Contains(msg, string(api.ScanCategorySAST)) {
				t.Fatalf("message %q must name uncovered root root-b and category %s", msg, api.ScanCategorySAST)
			}
			uncovered, ok := got["uncovered_roots"].([]any)
			if !ok || len(uncovered) != 1 {
				t.Fatalf("uncovered_roots = %#v, want 1 entry for root-b (receipt=%s)", got["uncovered_roots"], raw)
			}
			if len(tc.findings) > 0 {
				if fc, _ := got["findings_count"].(float64); int(fc) != len(tc.findings) {
					t.Fatalf("findings_count = %v, want %d", got["findings_count"], len(tc.findings))
				}
				if fs, _ := got["findings_stored"].(float64); int(fs) != len(tc.findings) {
					t.Fatalf("findings_stored = %v, want %d", got["findings_stored"], len(tc.findings))
				}
				findings, _ := got["findings"].([]any)
				if len(findings) != len(tc.findings) {
					t.Fatalf("full-view findings = %d, want %d", len(findings), len(tc.findings))
				}
			}
		})
	}
}
