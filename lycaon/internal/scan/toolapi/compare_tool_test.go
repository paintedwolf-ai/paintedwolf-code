package toolapi_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScanCompareToolDiffsFindings(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "tool.db")

	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	projectDir := t.TempDir()

	oldID := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectDir,
		findings: []api.SecurityFinding{
			findingstest.Finding("gone", api.FindingLevelHigh, "", "a.go", 1),
		},
	})
	newID := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectDir,
	})

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(reg, coord, scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, scancadence.New(store, coord, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil))

	raw, err := reg.Run(context.Background(), "scan_compare", map[string]any{
		"old_scan_id": oldID,
		"new_scan_id": newID,
	}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "scan_compare tool", err)

	var resp scanbase.Comparison
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		testutil.FailErr(t, "unmarshal compare response", err)
	}
	if resp.ResolvedCount != 1 || resp.NewCount != 0 {
		t.Fatalf("compare = %+v", resp)
	}
}

func TestScanCompareToolAcceptsShortBoardIDs(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "tool-short.db")

	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	projectDir := t.TempDir()

	oldID := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectDir,
		findings: []api.SecurityFinding{
			findingstest.Finding("gone", api.FindingLevelHigh, "", "a.go", 1),
		},
	})
	newID := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectDir,
	})

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(reg, coord, scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, scancadence.New(store, coord, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil))

	raw, err := reg.Run(context.Background(), "scan_compare", map[string]any{
		"old_scan_id": oldID[:8],
		"new_scan_id": newID[:8],
	}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "scan_compare short ids", err)

	var resp scanbase.Comparison
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		testutil.FailErr(t, "unmarshal compare response", err)
	}
	if resp.OldScanID != oldID || resp.NewScanID != newID {
		t.Fatalf("ids = old %q new %q want old %q new %q", resp.OldScanID, resp.NewScanID, oldID, newID)
	}
}

func TestScanCompareToolAutoBaselineOmitsOldScanID(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "tool-auto.db")

	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	projectDir := t.TempDir()

	oldID := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectDir,
		findings: []api.SecurityFinding{
			findingstest.Finding("gone", api.FindingLevelHigh, "", "a.go", 1),
		},
	})
	newID := seedCompareScan(t, store, compareSeedOpts{
		projectDir: projectDir,
	})

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(reg, coord, scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, scancadence.New(store, coord, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil))

	raw, err := reg.Run(context.Background(), "scan_compare", map[string]any{
		"new_scan_id": newID,
	}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "scan_compare auto baseline", err)

	var resp scanbase.Comparison
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		testutil.FailErr(t, "unmarshal compare response", err)
	}
	if resp.OldScanID != oldID || resp.NewScanID != newID {
		t.Fatalf("ids = old %q new %q want old %q new %q", resp.OldScanID, resp.NewScanID, oldID, newID)
	}
	if resp.ResolvedCount != 1 || resp.NewCount != 0 {
		t.Fatalf("compare = %+v", resp)
	}
}

func TestScanCompareToolResolvesShortIDInSecondFolder(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "tool-second-folder.db")

	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	primaryDir := t.TempDir()
	secondDir := t.TempDir()

	oldID := seedCompareScan(t, store, compareSeedOpts{
		projectDir: secondDir,
		findings: []api.SecurityFinding{
			findingstest.Finding("gone", api.FindingLevelHigh, "", "b.go", 2),
		},
	})
	newID := seedCompareScan(t, store, compareSeedOpts{
		projectDir: secondDir,
	})

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(reg, coord, scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, scancadence.New(store, coord, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil))

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{
				{ID: "r1", Label: "primary", Path: primaryDir, IsPrimary: true},
				{ID: "r2", Label: "secondary", Path: secondDir},
			},
			ActiveRootID: "r1",
		},
	}

	raw, err := reg.Run(context.Background(), "scan_compare", map[string]any{
		"old_scan_id": oldID[:8],
		"new_scan_id": newID[:8],
	}, tctx)
	testutil.FailErr(t, "scan_compare short ids in second folder", err)

	var resp scanbase.Comparison
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		testutil.FailErr(t, "unmarshal compare response", err)
	}
	if resp.OldScanID != oldID || resp.NewScanID != newID {
		t.Fatalf("ids = old %q new %q want old %q new %q", resp.OldScanID, resp.NewScanID, oldID, newID)
	}
	if resp.ResolvedCount != 1 || resp.NewCount != 0 {
		t.Fatalf("compare = %+v", resp)
	}
}

func seedCompareScanWithID(t *testing.T, store *scanbase.SQLStore, id, projectDir string, findings ...api.SecurityFinding) string {
	t.Helper()
	canonical, err := scanbase.CanonicalPath(projectDir)
	testutil.FailErr(t, "canonical dir", err)
	rec := api.CodeScan{
		ScanSource:           api.ScanSource{SourceSnapshotID: "snap-" + id, SourceCaptureQuality: "exact", SourceAdmissionMode: "scope"},
		ID:                   id,
		CanonicalPath:        canonical,
		Categories:           []api.ScanCategory{api.ScanCategorySecurity},
		ScannerID:            "lycaon-sast",
		AssessmentID:         "assess-" + id,
		TargetKind:           api.ScanTargetFull,
		FingerprintScheme:    api.ScanFingerprintScheme,
		ExecutionFingerprint: "test-exec",
		Status:               api.CodeScanStatusPending,
		CreatedAt:            time.Now().UTC(),
		Trigger:              api.ScanTriggerManual,
	}
	testutil.FailErr(t, "insert scan "+id, store.Runs.Insert(context.Background(), rec, nil, ""))
	claimed := claimScan(t, store, id)
	_, err = store.Runs.MarkComplete(context.Background(), claimed, &scanoutput.Result{
		FindingsCount: len(findings),
		Findings:      findings,
	})
	testutil.FailErr(t, "complete scan "+id, err)
	testutil.FailErr(t, "save ingest "+id, store.Findings.SaveIngest(context.Background(), id, evidence.Record{
		GateVerdict: string(evidence.GateVerdictPassed),
		Artifacts: map[string]any{
			"findings":        findings,
			"guidance":        []api.ScanGuidanceSummary{},
			"findings_count":  len(findings),
			"findings_stored": len(findings),
		},
	}))
	return id
}

func TestScanCompareToolRejectsAmbiguousShortIDAcrossFoldersInBothOrders(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "tool-ambiguous.db")
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	dirAmb := t.TempDir()
	dirOne := t.TempDir()

	for _, id := range []string{"deadbeef-0000-4000-8000-000000000001", "deadbeef-0000-4000-8000-000000000002"} {
		seedCompareScanWithID(t, store, id, dirAmb)
	}
	uniqueInOne := seedCompareScanWithID(t, store, "deadbeef-0000-4000-8000-000000000003", dirOne)
	baseInOne := seedCompareScanWithID(t, store, "cafebabe-0000-4000-8000-000000000001", dirOne,
		findingstest.Finding("gone", api.FindingLevelHigh, "", "a.go", 1))

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(reg, coord, scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, scancadence.New(store, coord, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil))

	orders := []struct {
		name  string
		roots []projectroot.RootRef
	}{
		{
			name: "ambiguous_first",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "amb", Path: dirAmb, IsPrimary: true},
				{ID: "r2", Label: "one", Path: dirOne},
			},
		},
		{
			name: "single_first",
			roots: []projectroot.RootRef{
				{ID: "r1", Label: "one", Path: dirOne, IsPrimary: true},
				{ID: "r2", Label: "amb", Path: dirAmb},
			},
		},
	}

	for _, order := range orders {
		t.Run(order.name, func(t *testing.T) {
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "sess-1"},
				Source:   tools.InvocationSource{Roots: order.roots, ActiveRootID: "r1"},
			}

			if _, err := reg.Run(context.Background(), "scan_compare", map[string]any{
				"old_scan_id": baseInOne,
				"new_scan_id": "deadbeef",
			}, tctx); err == nil || !strings.Contains(strings.ToLower(err.Error()), "ambiguous") {
				t.Fatalf("ambiguous new_scan_id err = %v, want ambiguous error", err)
			}

			if _, err := reg.Run(context.Background(), "scan_compare", map[string]any{
				"old_scan_id": "deadbeef",
				"new_scan_id": baseInOne,
			}, tctx); err == nil || !strings.Contains(strings.ToLower(err.Error()), "ambiguous") {
				t.Fatalf("ambiguous old_scan_id err = %v, want ambiguous error", err)
			}

			raw, err := reg.Run(context.Background(), "scan_compare", map[string]any{
				"old_scan_id": baseInOne,
				"new_scan_id": uniqueInOne,
			}, tctx)
			testutil.FailErr(t, "exact full UUID scan_compare", err)
			var resp scanbase.Comparison
			testutil.FailErr(t, "unmarshal compare response", json.Unmarshal([]byte(raw), &resp))
			if resp.OldScanID != baseInOne || resp.NewScanID != uniqueInOne {
				t.Fatalf("ids = old %q new %q, want %q / %q", resp.OldScanID, resp.NewScanID, baseInOne, uniqueInOne)
			}
		})
	}
}
