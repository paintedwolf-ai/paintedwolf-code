package toolapi_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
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
			Status:           wire.CodeScanStatusQueued,
			CreatedAt:        at,
		}
		err := store.Runs.Insert(t.Context(), scan, nil, "")
		testutil.FailErr(t, "insert scan "+id, err)
		claimed := claimScan(t, store, id)
		completed, err := store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{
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
		err = store.Findings.RecordFindingEvents(t.Context(), completed, introduced, fixed, at)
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
	rawOffSingle, err := reg.Run(t.Context(), "scan_query", map[string]any{
		"scan_ids": []any{"scan-a-2"},
		"view":     "findings",
		"offset":   1,
		"limit":    1,
	}, tctx)
	testutil.FailErr(t, "single-scan offset query", err)
	var singleOff wire.ScanQueryResponse
	testutil.FailErr(t, "unmarshal single-scan offset", json.Unmarshal([]byte(rawOffSingle), &singleOff))
	if singleOff.TotalMatch != 2 || len(singleOff.Findings) != 1 || singleOff.Findings[0].RuleID != "rule-new" {
		t.Fatalf("single-scan offset=1 got %+v, want [rule-new]", singleOff.Findings)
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
