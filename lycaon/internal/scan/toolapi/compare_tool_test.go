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
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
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
		ID:                   id,
		CanonicalPath:        canonical,
		Categories:           []api.ScanCategory{api.ScanCategorySecurity},
		ScannerID:            "lycaon-sast",
		AssessmentID:         "assess-" + id,
		TargetKind:           api.ScanTargetFull,
		SourceSnapshotID:     "snap-" + id,
		SourceCaptureQuality: "exact",
		SourceAdmissionMode:  "scope",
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

func TestScanCompareToolScopedBaselineSkipsInvisibleAndScopesCounts(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "tool-scoped-compare.db")
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	dir := t.TempDir()
	canonical, err := scanbase.CanonicalPath(dir)
	testutil.FailErr(t, "canonical dir", err)

	seedPass := func(passID, rootID, incarnation string, scanID string, order int64, findings ...api.SecurityFinding) {
		t.Helper()
		seedCompareScanWithID(t, store, scanID, dir, findings...)
		now := time.Now().UTC()
		ts := now.Format(time.RFC3339)
		testutil.FailErr(t, "insert pass "+passID, store.FullPasses.InsertFullPass(context.Background(), scanbase.FullPassDraft{
			ID:            passID,
			CanonicalPath: canonical,
			Scanners:      []string{"lycaon-sast"},
			Trigger:       api.ScanTriggerManual,
			RequestedAt:   now,
			StartOrder:    order,
			RequiredRoots: []scanbase.RequiredRoot{{
				ProjectID:     "proj-1",
				RootID:        rootID,
				Incarnation:   incarnation,
				CanonicalPath: canonical,
				Scanners:      []string{"lycaon-sast"},
			}},
		}))
		_, err := sqlDB.ExecContext(context.Background(), `
			INSERT OR IGNORE INTO security_assessments (
				id, canonical_path, source_snapshot_id, required_scanners_json, is_complete,
				target_kind, target_paths_json, deleted_paths_json, trigger, created_at
			) VALUES (?, ?, ?, '["lycaon-sast"]', 1, 'full', '[]', '[]', 'manual', ?)`, passID, canonical, "snap-"+scanID, ts)
		testutil.FailErr(t, "insert assessment "+passID, err)
		_, err = sqlDB.ExecContext(context.Background(),
			`INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES (?, ?, ?)`, passID, scanID, ts)
		testutil.FailErr(t, "bind scan "+scanID, err)
	}

	visPersisted := findingstest.Finding("rule-persisted", api.FindingLevelMedium, "", "pkg/keep.go", 10)
	visResolved := findingstest.Finding("rule-resolved", api.FindingLevelLow, "", "pkg/old.go", 5)
	hidResolved := findingstest.Finding("rule-hid-resolved", api.FindingLevelHigh, "", "secret/old.go", 7)
	visNew := findingstest.Finding("rule-new", api.FindingLevelHigh, "", "pkg/new.go", 20)
	hidNew := findingstest.Finding("rule-hid-new", api.FindingLevelCritical, "", "secret/new.go", 30)

	// s1 is visible (incarnation inc-1); s2 is newer but belongs to another incarnation (inc-2); s3 is visible (inc-1).
	seedPass("pass-1", "r1", "inc-1", "scan-vis-1", 1, visPersisted, visResolved, hidResolved)
	seedPass("pass-2", "r1", "inc-2", "scan-hid-2", 2, visPersisted)
	seedPass("pass-3", "r1", "inc-1", "scan-vis-3", 3, visPersisted, visNew, hidNew)

	views := scantoolapi.ResultViews{
		Reads:      store.Reads,
		FullPasses: store.FullPasses,
		ResolveScope: func(_ context.Context, _ tools.ToolContext) (scantoolapi.CallerScope, error) {
			return scantoolapi.CallerScope{
				Enforced:  true,
				ProjectID: "proj-1",
				Folders: []scantoolapi.AuthorizedFolder{{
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

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterScanTools", scantoolapi.RegisterScanTools(reg, coord, views, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, scancadence.New(store, coord, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil))

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: dir, IsPrimary: true}}, ActiveRootID: "r1"},
	}

	// Omitting old_scan_id must skip invisible scan-hid-2 and pick scan-vis-1.
	raw, err := reg.Run(context.Background(), "scan_compare", map[string]any{
		"new_scan_id": "scan-vis-3",
	}, tctx)
	testutil.FailErr(t, "scan_compare default baseline", err)

	var resp scanbase.Comparison
	testutil.FailErr(t, "unmarshal compare response", json.Unmarshal([]byte(raw), &resp))
	if resp.OldScanID != "scan-vis-1" || resp.NewScanID != "scan-vis-3" {
		t.Fatalf("default baseline = (%q, %q), want (scan-vis-1, scan-vis-3)", resp.OldScanID, resp.NewScanID)
	}
	if resp.NewCount != 1 || resp.ResolvedCount != 1 || resp.PersistedCount != 1 {
		t.Fatalf("scoped counts = new:%d resolved:%d persisted:%d, want 1/1/1", resp.NewCount, resp.ResolvedCount, resp.PersistedCount)
	}
	if resp.NewByLevel[string(api.FindingLevelCritical)] != 0 || resp.NewByLevel[string(api.FindingLevelHigh)] != 1 {
		t.Fatalf("scoped new_by_level = %+v, want critical=0 high=1", resp.NewByLevel)
	}
	if resp.ResolvedByLevel[string(api.FindingLevelHigh)] != 0 || resp.ResolvedByLevel[string(api.FindingLevelLow)] != 1 {
		t.Fatalf("scoped resolved_by_level = %+v, want high=0 low=1", resp.ResolvedByLevel)
	}

	// Explicitly naming the hidden baseline must still be refused.
	if _, err := reg.Run(context.Background(), "scan_compare", map[string]any{
		"old_scan_id": "scan-hid-2",
		"new_scan_id": "scan-vis-3",
	}, tctx); err == nil {
		t.Fatal("explicit hidden old_scan_id unexpectedly succeeded")
	}
}
