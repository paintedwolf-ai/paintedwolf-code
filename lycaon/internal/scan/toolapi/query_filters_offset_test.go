package toolapi_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/advisory"
	"github.com/lycaon/lycaon/internal/evidence"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/testfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestScanQueryMultiScanAndGroupsApplyIntroducedFixedAndOffset(t *testing.T) {
	reg, _, store, projectDir := registerNativeScanTools(t)
	tctx := scanToolContext("sess-1", projectDir)

	t0 := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	t2 := t1.Add(time.Hour)

	fOld := wire.SecurityFinding{
		RuleID: "rule-old", Level: wire.FindingLevelHigh, Message: "old",
		Fingerprints: wire.SecurityFindingFingerprints{Primary: "fp-old"},
		Locations:    []wire.SecurityFindingLocation{{URI: "a.go", StartLine: 1}},
	}
	fFixed := wire.SecurityFinding{
		RuleID: "rule-fixed", Level: wire.FindingLevelMedium, Message: "fixed",
		Fingerprints: wire.SecurityFindingFingerprints{Primary: "fp-fixed"},
		Locations:    []wire.SecurityFindingLocation{{URI: "b.go", StartLine: 2}},
	}
	fNew := wire.SecurityFinding{
		RuleID: "rule-new", Level: wire.FindingLevelHigh, Message: "new",
		Fingerprints: wire.SecurityFindingFingerprints{Primary: "fp-new"},
		Locations:    []wire.SecurityFindingLocation{{URI: "c.go", StartLine: 3}},
	}
	fOther := wire.SecurityFinding{
		RuleID: "rule-other", Level: wire.FindingLevelLow, Message: "other",
		Fingerprints: wire.SecurityFindingFingerprints{Primary: "fp-other"},
		Locations:    []wire.SecurityFindingLocation{{URI: "d.go", StartLine: 4}},
	}

	insertScan := func(id, scannerID, snapshotID string, at time.Time, findings, introduced, fixed []wire.SecurityFinding) {
		t.Helper()
		scan := wire.CodeScan{
			ID:               id,
			CanonicalPath:    projectDir,
			ScannerID:        scannerID,
			SourceSnapshotID: snapshotID,
			Categories:       []wire.ScanCategory{wire.ScanCategorySAST},
			Status:           wire.CodeScanStatusPending,
			CreatedAt:        at,
		}
		err := store.Runs.Insert(t.Context(), scan, nil, "")
		testutil.FailErr(t, "insert scan "+id, err)
		claimed := claimScan(t, store, id)
		_, err = store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{
			FindingsCount: len(findings),
			Findings:      findings,
		})
		testutil.FailErr(t, "mark complete "+id, err)
		err = store.Findings.SaveIngest(t.Context(), id, evidence.Record{
			GateVerdict: string(evidence.GateVerdictPassed),
			Artifacts: map[string]any{
				"findings":        findings,
				"guidance":        []wire.ScanGuidanceSummary{},
				"findings_count":  len(findings),
				"findings_stored": len(findings),
			},
		})
		testutil.FailErr(t, "save ingest "+id, err)
		err = store.Findings.RecordFindingHistory(t.Context(), claimed, scanbase.FindingHistory{Introduced: introduced, Fixed: fixed}, at)
		testutil.FailErr(t, "record finding events "+id, err)
	}

	// Scan 1a (scanner-a) at t0 introduces fOld and fFixed.
	insertScan("scan-a-1", "scanner-a", "snap-1", t0, []wire.SecurityFinding{fOld, fFixed}, []wire.SecurityFinding{fOld, fFixed}, nil)
	// Scan 2a (scanner-a) at t2 keeps fOld, introduces fNew, and fixes fFixed.
	insertScan("scan-a-2", "scanner-a", "snap-2", t2, []wire.SecurityFinding{fOld, fNew}, []wire.SecurityFinding{fNew}, []wire.SecurityFinding{fFixed})
	// Scan 2b (scanner-b) at t2 on the same snapshot introduces fOther.
	insertScan("scan-b-2", "scanner-b", "snap-2", t2, []wire.SecurityFinding{fOther}, []wire.SecurityFinding{fOther}, nil)

	sinceStr := t1.Format(time.RFC3339)

	// Multi-scan findings query applies introduced_since and fixed_since.
	raw, err := reg.Run(t.Context(), "scan_query", map[string]any{
		"scan_ids":         []any{"scan-a-2", "scan-b-2"},
		"view":             "findings",
		"introduced_since": sinceStr,
		"fixed_since":      sinceStr,
	}, tctx)
	testutil.FailErr(t, "multi-scan query", err)
	var multi wire.ScanQueryResponse
	testutil.FailErr(t, "unmarshal multi-scan query", json.Unmarshal([]byte(raw), &multi))
	if multi.TotalMatch != 2 {
		t.Fatalf("multi-scan introduced_since total_match = %d, want 2 (fNew + fOther); findings=%+v", multi.TotalMatch, multi.Findings)
	}
	if len(multi.FixedFindings) != 1 || multi.FixedFindings[0].RuleID != "rule-fixed" {
		t.Fatalf("multi-scan fixed_since = %+v, want [rule-fixed]", multi.FixedFindings)
	}

	// Groups view applies introduced_since and fixed_since.
	rawGroups, err := reg.Run(t.Context(), "scan_query", map[string]any{
		"scan_ids":         []any{"scan-a-2", "scan-b-2"},
		"view":             "groups",
		"introduced_since": sinceStr,
		"fixed_since":      sinceStr,
	}, tctx)
	testutil.FailErr(t, "groups query", err)
	var grp struct {
		TotalMatch    int                    `json:"total_match"`
		FixedFindings []wire.SecurityFinding `json:"fixed_findings"`
	}
	testutil.FailErr(t, "unmarshal groups query", json.Unmarshal([]byte(rawGroups), &grp))
	if grp.TotalMatch != 2 {
		t.Fatalf("groups introduced_since total_match = %d, want 2", grp.TotalMatch)
	}
	if len(grp.FixedFindings) != 1 || grp.FixedFindings[0].RuleID != "rule-fixed" {
		t.Fatalf("groups fixed_since = %+v, want [rule-fixed]", grp.FixedFindings)
	}

	// Findings view respects offset (both single-scan and multi-scan).
	rawOffSingle0, err := reg.Run(t.Context(), "scan_query", map[string]any{
		"scan_ids": []any{"scan-a-2"},
		"view":     "findings",
		"offset":   0,
		"limit":    1,
	}, tctx)
	testutil.FailErr(t, "single-scan offset=0 query", err)
	var singleOff0 wire.ScanQueryResponse
	testutil.FailErr(t, "unmarshal single-scan offset=0", json.Unmarshal([]byte(rawOffSingle0), &singleOff0))

	rawOffSingle, err := reg.Run(t.Context(), "scan_query", map[string]any{
		"scan_ids": []any{"scan-a-2"},
		"view":     "findings",
		"offset":   1,
		"limit":    1,
	}, tctx)
	testutil.FailErr(t, "single-scan offset=1 query", err)
	var singleOff wire.ScanQueryResponse
	testutil.FailErr(t, "unmarshal single-scan offset=1", json.Unmarshal([]byte(rawOffSingle), &singleOff))
	if singleOff0.TotalMatch != 2 || len(singleOff0.Findings) != 1 || singleOff.TotalMatch != 2 || len(singleOff.Findings) != 1 {
		t.Fatalf("single-scan pagination got page0=%+v page1=%+v", singleOff0, singleOff)
	}
	if singleOff0.Findings[0].RuleID == singleOff.Findings[0].RuleID {
		t.Fatalf("single-scan offset=1 repeated page 0 finding %q", singleOff.Findings[0].RuleID)
	}
	if singleOff0.Findings[0].RuleID != "rule-new" || singleOff.Findings[0].RuleID != "rule-old" {
		t.Fatalf("single-scan pages = [%q, %q], want [rule-new, rule-old]", singleOff0.Findings[0].RuleID, singleOff.Findings[0].RuleID)
	}

	rawOffMulti, err := reg.Run(t.Context(), "scan_query", map[string]any{
		"scan_ids": []any{"scan-a-2", "scan-b-2"},
		"view":     "findings",
		"offset":   2,
		"limit":    1,
	}, tctx)
	testutil.FailErr(t, "multi-scan offset query", err)
	var multiOff wire.ScanQueryResponse
	testutil.FailErr(t, "unmarshal multi-scan offset", json.Unmarshal([]byte(rawOffMulti), &multiOff))
	if multiOff.TotalMatch != 3 || len(multiOff.Findings) != 1 {
		t.Fatalf("multi-scan offset=2 got total=%d len=%d, want total=3 len=1", multiOff.TotalMatch, len(multiOff.Findings))
	}
}

func TestScanQueryMergeEarliestDateBeforeFilteringBothOrdersAndViews(t *testing.T) {
	reg, _, store, projectDir := registerNativeScanTools(t)
	tctx := scanToolContext("sess-1", projectDir)

	t0 := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	t2 := t1.Add(time.Hour)

	const cve = "CVE-2026-4242"
	advA := scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
		DriverID:  "scanner-a",
		RuleID:    advisory.RuleID(advisory.BuildAdvisoryRef(cve)),
		Level:     wire.FindingLevelMedium,
		Message:   "advisory from scanner-a",
		Kind:      wire.FindingKindSCA,
		Locations: []wire.SecurityFindingLocation{{URI: "go.mod", StartLine: 1}},
		Advisory:  testfixture.AdvisoryWithPackage(cve, "example/pkg", "1.0.0", "go"),
	})
	advB := scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
		DriverID:  "scanner-b",
		RuleID:    advisory.RuleID(advisory.BuildAdvisoryRef(cve)),
		Level:     wire.FindingLevelHigh,
		Message:   "advisory from scanner-b with higher severity",
		Kind:      wire.FindingKindSCA,
		Locations: []wire.SecurityFindingLocation{{URI: "go.mod", StartLine: 1}},
		Advisory:  testfixture.AdvisoryWithPackage(cve, "example/pkg", "1.0.0", "go"),
	})
	freshOnly := wire.SecurityFinding{
		RuleID:       "rule-fresh",
		Level:        wire.FindingLevelHigh,
		Message:      "genuinely introduced after cutoff",
		Fingerprints: wire.SecurityFindingFingerprints{Primary: "fp-fresh"},
		Locations:    []wire.SecurityFindingLocation{{URI: "main.go", StartLine: 5}},
	}

	insert := func(id, scannerID, snapshotID string, at time.Time, findings, introduced []wire.SecurityFinding) {
		t.Helper()
		scan := wire.CodeScan{
			ID:               id,
			CanonicalPath:    projectDir,
			ScannerID:        scannerID,
			SourceSnapshotID: snapshotID,
			Categories:       []wire.ScanCategory{wire.ScanCategorySCA},
			Status:           wire.CodeScanStatusPending,
			CreatedAt:        at,
		}
		testutil.FailErr(t, "insert "+id, store.Runs.Insert(t.Context(), scan, nil, ""))
		claimed := claimScan(t, store, id)
		_, err := store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{
			FindingsCount: len(findings),
			Findings:      findings,
		})
		testutil.FailErr(t, "mark complete "+id, err)
		testutil.FailErr(t, "save ingest "+id, store.Findings.SaveIngest(t.Context(), id, evidence.Record{
			GateVerdict: string(evidence.GateVerdictPassed),
			Artifacts: map[string]any{
				"findings":        findings,
				"guidance":        []wire.ScanGuidanceSummary{},
				"findings_count":  len(findings),
				"findings_stored": len(findings),
			},
		}))
		testutil.FailErr(t, "record events "+id, store.Findings.RecordFindingHistory(t.Context(), claimed, scanbase.FindingHistory{Introduced: introduced}, at))
	}

	// scanner-a first saw the advisory at t0 (before cutoff t1);
	// scanner-b first saw the same advisory at t2 (after cutoff t1).
	insert("scan-a-1", "scanner-a", "snap-1", t0, []wire.SecurityFinding{advA}, []wire.SecurityFinding{advA})
	insert("scan-a-2", "scanner-a", "snap-2", t2, []wire.SecurityFinding{advA}, nil)
	insert("scan-b-2", "scanner-b", "snap-2", t2, []wire.SecurityFinding{advB, freshOnly}, []wire.SecurityFinding{advB, freshOnly})

	sinceStr := t1.Format(time.RFC3339)
	orders := [][]any{
		{"scan-a-2", "scan-b-2"},
		{"scan-b-2", "scan-a-2"},
	}

	for _, order := range orders {
		rawFindings, err := reg.Run(t.Context(), "scan_query", map[string]any{
			"scan_ids":         order,
			"view":             "findings",
			"introduced_since": sinceStr,
		}, tctx)
		testutil.FailErr(t, "findings query", err)
		var fResp wire.ScanQueryResponse
		testutil.FailErr(t, "unmarshal findings", json.Unmarshal([]byte(rawFindings), &fResp))
		if fResp.TotalMatch != 1 || len(fResp.Findings) != 1 || fResp.Findings[0].RuleID != "rule-fresh" {
			t.Fatalf("order=%v view=findings: got total=%d findings=%+v, want only [rule-fresh] (merged advisory introduced at t0 must be excluded)", order, fResp.TotalMatch, fResp.Findings)
		}

		rawGroups, err := reg.Run(t.Context(), "scan_query", map[string]any{
			"scan_ids":         order,
			"view":             "groups",
			"introduced_since": sinceStr,
		}, tctx)
		testutil.FailErr(t, "groups query", err)
		var gResp struct {
			TotalMatch int `json:"total_match"`
		}
		testutil.FailErr(t, "unmarshal groups", json.Unmarshal([]byte(rawGroups), &gResp))
		if gResp.TotalMatch != 1 {
			t.Fatalf("order=%v view=groups: total_match = %d, want 1 (merged advisory introduced at t0 must be excluded)", order, gResp.TotalMatch)
		}
	}
}
