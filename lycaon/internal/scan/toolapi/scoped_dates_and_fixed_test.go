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

func setupScopedHistoryFixture(t *testing.T, dbName string) (ResultViews, *scanbase.CoordinatorImpl, tools.ToolContext, time.Time) {
	t.Helper()
	ctx := t.Context()
	store := testdbfixture.Open(t, dbName)
	sqlStore := scanbase.NewSQLStore(store)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)
	dirA := t.TempDir()
	canonA, err := scanbase.CanonicalPath(dirA)
	testutil.FailErr(t, "canonical dirA", err)

	t0 := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	t2 := t1.Add(time.Hour)

	seedScan := func(id, assessID, scanner, snapID string, findings, introduced, fixed []api.SecurityFinding, at time.Time) {
		t.Helper()
		rec := api.CodeScan{
			ScanSource: api.ScanSource{SourceSnapshotID: snapID, SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope)},
			ID:         id, AssessmentID: assessID, CanonicalPath: canonA, ScannerID: scanner,
			Categories: []api.ScanCategory{api.ScanCategorySAST},
			Status:     api.CodeScanStatusPending, Trigger: api.ScanTriggerManual,
			TargetKind: api.ScanTargetFull,
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion: "v1", ScannerID: scanner, Engine: "test", Driver: "test",
				ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme: api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: api.ScanFingerprintScheme,
			CreatedAt: at,
		}
		testutil.FailErr(t, "insert "+id, sqlStore.Runs.Insert(ctx, rec, nil, ""))
		claimed, err := sqlStore.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "claim "+id, err)
		won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{
			FindingsCount: len(findings),
			Findings:      findings,
		})
		testutil.FailErr(t, "complete "+id, err)
		if !won {
			t.Fatalf("MarkComplete lost for %s", id)
		}
		testutil.FailErr(t, "ingest "+id, sqlStore.Findings.SaveIngest(ctx, id, evidence.Record{
			GateVerdict: string(evidence.GateVerdictPassed),
			Artifacts: map[string]any{
				"findings":        findings,
				"guidance":        []api.ScanGuidanceSummary{},
				"findings_count":  len(findings),
				"findings_stored": len(findings),
				"findings_merged": 0,
			},
		}))
		testutil.FailErr(t, "record finding events "+id, sqlStore.Findings.RecordFindingEvents(ctx, claimed, introduced, fixed, at))
	}

	fOld := api.SecurityFinding{
		RuleID: "rule-old-vis", Level: api.FindingLevelHigh, Message: "old visible finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-old-vis"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/old.go", StartLine: 10}},
	}
	fFixedVis := api.SecurityFinding{
		RuleID: "rule-fixed-vis", Level: api.FindingLevelMedium, Message: "fixed inside readable scope",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-fixed-vis"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/fixed.go", StartLine: 12}},
	}
	fFixedHid := api.SecurityFinding{
		RuleID: "rule-fixed-hid", Level: api.FindingLevelHigh, Message: "fixed inside restricted secret path",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-fixed-hid"},
		Locations:    []api.SecurityFindingLocation{{URI: "secret/fixed.go", StartLine: 14}},
	}
	fNewVis := api.SecurityFinding{
		RuleID: "rule-new-vis", Level: api.FindingLevelHigh, Message: "new visible finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-new-vis"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/new.go", StartLine: 20}},
	}
	fNewHid := api.SecurityFinding{
		RuleID: "rule-new-hid", Level: api.FindingLevelHigh, Message: "new hidden finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-new-hid"},
		Locations:    []api.SecurityFindingLocation{{URI: "secret/new.go", StartLine: 22}},
	}
	fOtherVis := api.SecurityFinding{
		RuleID: "rule-other-vis", Level: api.FindingLevelLow, Message: "other scanner visible finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-other-vis"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/other.go", StartLine: 30}},
	}

	seedScan("scan-a-1", "a1", "scanner-a", "snap-1",
		[]api.SecurityFinding{fOld, fFixedVis, fFixedHid},
		[]api.SecurityFinding{fOld, fFixedVis, fFixedHid},
		nil, t0)
	seedScan("scan-a-2", "a2", "scanner-a", "snap-2",
		[]api.SecurityFinding{fOld, fNewVis, fNewHid},
		[]api.SecurityFinding{fNewVis, fNewHid},
		[]api.SecurityFinding{fFixedVis, fFixedHid}, t2)
	seedScan("scan-b-2", "b2", "scanner-b", "snap-2",
		[]api.SecurityFinding{fOtherVis},
		[]api.SecurityFinding{fOtherVis},
		nil, t2)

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
	return views, coord, tctx, t1
}

func TestScopedFixedFindingsObeyCallerPathScopeInPackAndGroups(t *testing.T) {
	views, coord, tctx, cutoff := setupScopedHistoryFixture(t, "toolapi-scoped-fixed.db")
	sinceStr := cutoff.Format(time.RFC3339)

	t.Run("pack", func(t *testing.T) {
		packOut, err := views.runScanQuery(t.Context(), map[string]any{
			"scan_ids":    []string{"scan-a-2", "scan-b-2"},
			"view":        "findings",
			"fixed_since": sinceStr,
		}, tctx, coord, nil)
		testutil.FailErr(t, "runScanQuery pack fixed_since", err)
		if strings.Contains(packOut, "secret/fixed.go") || strings.Contains(packOut, "rule-fixed-hid") {
			t.Fatalf("pack fixed_since leaked out-of-scope fixed finding: %s", packOut)
		}
		var packResp ScanPackQueryResponse
		testutil.FailErr(t, "unmarshal pack response", json.Unmarshal([]byte(packOut), &packResp))
		if len(packResp.FixedFindings) != 1 || packResp.FixedFindings[0].RuleID != "rule-fixed-vis" {
			t.Fatalf("pack fixed_findings = %+v, want only [rule-fixed-vis]", packResp.FixedFindings)
		}
	})

	t.Run("groups", func(t *testing.T) {
		grpOut, err := views.runScanQuery(t.Context(), map[string]any{
			"scan_ids":    []string{"scan-a-2", "scan-b-2"},
			"view":        "groups",
			"fixed_since": sinceStr,
		}, tctx, coord, nil)
		testutil.FailErr(t, "runScanQuery groups fixed_since", err)
		if strings.Contains(grpOut, "secret/fixed.go") || strings.Contains(grpOut, "rule-fixed-hid") {
			t.Fatalf("groups fixed_since leaked out-of-scope fixed finding: %s", grpOut)
		}
		var grpResp ScanGroupsQueryResult
		testutil.FailErr(t, "unmarshal groups response", json.Unmarshal([]byte(grpOut), &grpResp))
		if len(grpResp.FixedFindings) != 1 || grpResp.FixedFindings[0].RuleID != "rule-fixed-vis" {
			t.Fatalf("groups fixed_findings = %+v, want only [rule-fixed-vis]", grpResp.FixedFindings)
		}
	})
}

func TestScopedSingleScanQueryAppliesIntroducedSinceAndFixedSince(t *testing.T) {
	views, coord, tctx, cutoff := setupScopedHistoryFixture(t, "toolapi-scoped-single-dates.db")
	sinceStr := cutoff.Format(time.RFC3339)

	t.Run("introduced_since", func(t *testing.T) {
		out, err := views.runScanQuery(t.Context(), map[string]any{
			"scan_ids":         []string{"scan-a-2"},
			"view":             "findings",
			"introduced_since": sinceStr,
		}, tctx, coord, nil)
		testutil.FailErr(t, "runScanQuery single scoped scan introduced_since", err)
		if strings.Contains(out, "secret/new.go") {
			t.Fatalf("single scoped scan query leaked restricted path: %s", out)
		}
		var resp api.ScanQueryResponse
		testutil.FailErr(t, "unmarshal single scoped scan response", json.Unmarshal([]byte(out), &resp))
		if resp.TotalMatch != 1 || len(resp.Findings) != 1 || resp.Findings[0].RuleID != "rule-new-vis" {
			t.Fatalf("single scoped scan introduced_since got total=%d findings=%+v, want only [rule-new-vis]", resp.TotalMatch, resp.Findings)
		}
		if resp.Findings[0].History == nil || resp.Findings[0].History.IntroducedAt.Before(cutoff) {
			t.Fatalf("single scoped scan finding missing stamped history >= cutoff: %+v", resp.Findings[0].History)
		}
	})

	t.Run("fixed_since", func(t *testing.T) {
		out, err := views.runScanQuery(t.Context(), map[string]any{
			"scan_ids":    []string{"scan-a-2"},
			"view":        "findings",
			"fixed_since": sinceStr,
		}, tctx, coord, nil)
		testutil.FailErr(t, "runScanQuery single scoped scan fixed_since", err)
		if strings.Contains(out, "secret/fixed.go") || strings.Contains(out, "rule-fixed-hid") {
			t.Fatalf("single scoped scan fixed_since leaked restricted path: %s", out)
		}
		var resp api.ScanQueryResponse
		testutil.FailErr(t, "unmarshal single scoped scan fixed_since response", json.Unmarshal([]byte(out), &resp))
		if len(resp.FixedFindings) != 1 || resp.FixedFindings[0].RuleID != "rule-fixed-vis" {
			t.Fatalf("single scoped scan fixed_since got %+v, want only [rule-fixed-vis]", resp.FixedFindings)
		}
	})
}
