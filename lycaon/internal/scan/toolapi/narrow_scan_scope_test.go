package toolapi

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanhints "github.com/lycaon/lycaon/internal/scan/hints"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedNarrowScanFixture(t *testing.T, ctx context.Context, sqlStore *scanbase.SQLStore, canon string) (api.CodeScan, api.SecurityFinding) {
	t.Helper()
	t0 := time.Date(2026, 4, 2, 22, 0, 0, 0, time.UTC)

	visFinding := api.SecurityFinding{
		RuleID:       "rule.vis",
		Level:        api.FindingLevelHigh,
		Message:      "visible unmapped sast",
		Locations:    []api.SecurityFindingLocation{{URI: "visible/app.go", StartLine: 10}},
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-vis"},
		Properties: &api.SecurityFindingProperties{
			Lycaon: &api.SecurityFindingLycaonProperties{
				Kind:     api.FindingKindSAST,
				HintCode: scanhints.DefaultUnmappedHintCode,
			},
		},
	}
	hidSASTFinding := api.SecurityFinding{
		RuleID:       "rule.hid.sast",
		Level:        api.FindingLevelLow,
		Message:      "hidden unmapped sast",
		Locations:    []api.SecurityFindingLocation{{URI: "secret/internal.go", StartLine: 15}},
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-hid-sast"},
		Properties: &api.SecurityFindingProperties{
			Lycaon: &api.SecurityFindingLycaonProperties{
				Kind:     api.FindingKindSAST,
				HintCode: scanhints.DefaultUnmappedHintCode,
			},
		},
	}
	hidFinding := api.SecurityFinding{
		RuleID:       "rule.hid",
		Level:        api.FindingLevelMedium,
		Message:      "hidden sca",
		Locations:    []api.SecurityFindingLocation{{URI: "secret/keys.go", StartLine: 20}},
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-hid"},
		Properties: &api.SecurityFindingProperties{
			Lycaon: &api.SecurityFindingLycaonProperties{
				Kind: api.FindingKindSCA,
			},
		},
	}

	delta := &api.ScanDelta{
		BaseSnapshotID: "snap-base",
		Status:         "complete",
		Counts: &api.ScanDeltaCounts{
			Introduced: 2,
			Fixed:      1,
			Persisted:  1,
		},
		UnavailablePaths: []string{"visible/skip.go", "secret/skip.go"},
	}
	rec := api.CodeScan{
		ID: "scan-delta-merged", CanonicalPath: canon,
		SourceSnapshotID: "snap-head", ScannerID: "opengrep",
		Categories: []api.ScanCategory{api.ScanCategorySAST},
		Status:     api.CodeScanStatusPending, Trigger: api.ScanTriggerManual,
		TargetKind:  api.ScanTargetPaths,
		TargetPaths: []string{"visible/app.go", "secret/keys.go"},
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
	testutil.FailErr(t, "Insert", sqlStore.Runs.Insert(ctx, rec, nil, ""))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "ClaimNext", err)
	allFindings := []api.SecurityFinding{visFinding, hidSASTFinding, hidFinding}
	testutil.FailErr(t, "MarkDelta", sqlStore.Runs.MarkDelta(ctx, claimed, *delta))
	won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{
		FindingsCount: len(allFindings), Findings: allFindings,
	})
	testutil.FailErr(t, "MarkComplete", err)
	if !won {
		t.Fatal("MarkComplete lost")
	}
	testutil.FailErr(t, "SaveIngest", sqlStore.Findings.SaveIngest(ctx, rec.ID, evidence.Record{
		Artifacts: map[string]any{
			"findings":        allFindings,
			"findings_count":  len(allFindings),
			"findings_stored": len(allFindings),
			"findings_merged": 3,
		},
	}))
	return rec, visFinding
}

func assertNarrowScanLimited(t *testing.T, label string, got api.CodeScan, raw string) {
	t.Helper()
	if got.FindingsCount != 1 {
		t.Fatalf("%s limited findings_count = %d, want 1", label, got.FindingsCount)
	}
	if got.FindingsMerged != 0 {
		t.Fatalf("%s limited findings_merged = %d, want 0 (omitted)", label, got.FindingsMerged)
	}
	if got.FindingsByKind["sast"] != 1 || got.FindingsByKind["sca"] != 0 || len(got.FindingsByKind) != 1 {
		t.Fatalf("%s limited findings_by_kind = %+v, want map[sast:1]", label, got.FindingsByKind)
	}
	if got.UnmappedCount != 1 {
		t.Fatalf("%s limited unmapped_count = %d, want 1", label, got.UnmappedCount)
	}
	if got.Delta == nil {
		t.Fatalf("%s limited delta is nil, want delta without counts and without hidden paths", label)
	}
	if got.Delta.Counts != nil {
		t.Fatalf("%s limited delta.counts = %+v, want nil", label, got.Delta.Counts)
	}
	if len(got.Delta.UnavailablePaths) != 1 || got.Delta.UnavailablePaths[0] != "visible/skip.go" {
		t.Fatalf("%s limited delta.unavailable_paths = %+v, want [visible/skip.go]", label, got.Delta.UnavailablePaths)
	}
	if strings.Contains(raw, "secret/") {
		t.Fatalf("%s limited raw JSON leaked hidden path: %s", label, raw)
	}
}

func assertNarrowScanUnlimited(t *testing.T, label string, got api.CodeScan) {
	t.Helper()
	if got.FindingsCount != 3 || got.FindingsMerged != 3 {
		t.Fatalf("%s unlimited counts = (count=%d merged=%d), want (3, 3)", label, got.FindingsCount, got.FindingsMerged)
	}
	if got.FindingsByKind["sast"] != 2 || got.FindingsByKind["sca"] != 1 {
		t.Fatalf("%s unlimited findings_by_kind = %+v, want sast=2 sca=1", label, got.FindingsByKind)
	}
	if got.UnmappedCount != 2 {
		t.Fatalf("%s unlimited unmapped_count = %d, want 2", label, got.UnmappedCount)
	}
	if got.Delta == nil || got.Delta.Counts == nil || got.Delta.Counts.Introduced != 2 || got.Delta.Counts.Fixed != 1 || got.Delta.Counts.Persisted != 1 {
		t.Fatalf("%s unlimited delta.counts = %+v, want {2,1,1}", label, got.Delta)
	}
	if len(got.Delta.UnavailablePaths) != 2 {
		t.Fatalf("%s unlimited delta.unavailable_paths = %+v, want 2 paths", label, got.Delta.UnavailablePaths)
	}
}

func TestNarrowScanHidesWholeScanNumbersAndHiddenDeltaPaths(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "narrow-scan-scope.db")
	sqlStore := scanbase.NewSQLStore(rawDB)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)

	rootDir := t.TempDir()
	canon, err := scanbase.CanonicalPath(rootDir)
	testutil.FailErr(t, "CanonicalPath", err)

	rec, visFinding := seedNarrowScanFixture(t, ctx, sqlStore, canon)

	limitedScope := CallerScope{
		Enforced: true, ProjectID: "proj-n",
		Folders: []AuthorizedFolder{{
			RootID: "root-n", Incarnation: "inc-1", CanonicalPath: canon,
			Inventory: scanfindings.InventoryScope{
				RootPath:   canon,
				Restricted: true,
				Readable:   func(rel string) bool { return strings.HasPrefix(rel, "visible/") },
			},
		}},
	}
	unlimitedScope := CallerScope{
		Enforced: true, ProjectID: "proj-n",
		Folders: []AuthorizedFolder{{
			RootID: "root-n", Incarnation: "inc-1", CanonicalPath: canon,
			Inventory: scanfindings.InventoryScope{RootPath: canon, Restricted: false},
		}},
	}

	for _, tc := range []struct {
		name    string
		scope   CallerScope
		limited bool
	}{
		{"limited", limitedScope, true},
		{"unlimited", unlimitedScope, false},
	} {
		views := ResultViews{
			Reads:      sqlStore.Reads,
			FullPasses: sqlStore.FullPasses,
			ResolveScope: func(context.Context, tools.ToolContext) (CallerScope, error) {
				return tc.scope, nil
			},
		}
		tctx := tools.ToolContext{
			Source:  tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root-n", Path: rootDir, IsPrimary: true}}},
			Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		}

		listRaw, err := views.runScanList(ctx, map[string]any{"limit": 10}, tctx, coord)
		testutil.FailErr(t, tc.name+" runScanList", err)
		var listResp ListScansResponse
		testutil.FailErr(t, tc.name+" unmarshal list", json.Unmarshal([]byte(listRaw), &listResp))
		if len(listResp.Scans) != 1 {
			t.Fatalf("%s list scans = %d, want 1", tc.name, len(listResp.Scans))
		}

		sumRaw, err := views.runScanSummary(ctx, map[string]any{"scan_ids": []string{rec.ID}}, tctx, coord, nil)
		testutil.FailErr(t, tc.name+" runScanSummary", err)
		var sumResp api.CodeScan
		testutil.FailErr(t, tc.name+" unmarshal summary", json.Unmarshal([]byte(sumRaw), &sumResp))

		if tc.limited {
			assertNarrowScanLimited(t, "scan_list", listResp.Scans[0], listRaw)
			assertNarrowScanLimited(t, "scan_summary", sumResp, sumRaw)
		} else {
			assertNarrowScanUnlimited(t, "scan_list", listResp.Scans[0])
			assertNarrowScanUnlimited(t, "scan_summary", sumResp)
		}
	}

	// Limited reader with no hidden findings still drops whole-scan merged and delta counts.
	visOnly := api.CodeScan{
		ID: "scan-vis-only", CanonicalPath: canon, Status: api.CodeScanStatusComplete,
		ScanFindingCounts: api.ScanFindingCounts{
			FindingsCount:  1,
			FindingsStored: new(1),
			FindingsMerged: 2,
			FindingsByKind: map[string]int{"sast": 1},
			UnmappedCount:  1,
		},
		ScanDetails: api.ScanDetails{Findings: []api.SecurityFinding{visFinding}},
		Delta: &api.ScanDelta{
			BaseSnapshotID: "snap-base", Status: "complete",
			Counts: &api.ScanDeltaCounts{Introduced: 1, Fixed: 1, Persisted: 0},
		},
	}
	narrowedVisOnly, _, _ := limitedScope.NarrowScan(visOnly, limitedScope.Folders[0])
	if narrowedVisOnly.FindingsMerged != 0 {
		t.Fatalf("limited visOnly findings_merged = %d, want 0", narrowedVisOnly.FindingsMerged)
	}
	if narrowedVisOnly.Delta == nil || narrowedVisOnly.Delta.Counts != nil {
		t.Fatalf("limited visOnly delta.counts = %+v, want nil", narrowedVisOnly.Delta)
	}
}

func TestNarrowScanClassifiesEveryCodeScanField(t *testing.T) {
	type fieldPolicy string
	const (
		sameForAll fieldPolicy = "same_for_all"
		recomputed fieldPolicy = "recomputed"
		leftOut    fieldPolicy = "left_out"
	)

	// Every field on api.CodeScan must be explicitly assigned a NarrowScan policy.
	// Adding a new field to api.CodeScan fails this test until NarrowScan and
	// this table decide whether it is same_for_all, recomputed, or left_out.
	policy := map[string]fieldPolicy{
		"DetailPrunedAt":        sameForAll,
		"DetailsUnavailable":    recomputed,
		"ID":                    sameForAll,
		"CanonicalPath":         sameForAll,
		"Categories":            sameForAll,
		"ScannerID":             sameForAll,
		"ClaimedBy":             sameForAll,
		"ClaimToken":            sameForAll,
		"Attempt":               sameForAll,
		"HeartbeatAt":           sameForAll,
		"LeaseExpiresAt":        sameForAll,
		"Runtime":               sameForAll,
		"Progress":              sameForAll,
		"Delta":                 recomputed, // UnavailablePaths filtered; Counts left out when limited/hidden.
		"StartedAt":             sameForAll,
		"LongRunningAt":         sameForAll,
		"LongRunning":           sameForAll,
		"Status":                sameForAll,
		"AssessmentID":          sameForAll,
		"FindingSetID":          sameForAll,
		"TargetKind":            sameForAll,
		"TargetPaths":           recomputed,
		"DeletedPaths":          recomputed,
		"CoverageStatus":        recomputed,
		"FailureCode":           sameForAll,
		"ExecutionFingerprint":  sameForAll,
		"FingerprintScheme":     sameForAll,
		"ExecutionManifest":     sameForAll,
		"SourceCaptureQuality":  sameForAll,
		"SourceAdmissionMode":   sameForAll,
		"FindingsCount":         recomputed,
		"FindingsStored":        recomputed,
		"FindingsMerged":        leftOut,
		"FindingsByLevel":       recomputed,
		"FindingsByKind":        recomputed,
		"UnmappedCount":         recomputed,
		"TopLocations":          recomputed,
		"AgentBudget":           sameForAll,
		"ScanScope":             sameForAll,
		"SupportedQueryFilters": sameForAll,
		"Guidance":              recomputed,
		"Findings":              recomputed,
		"Ignored":               recomputed,
		"Warnings":              recomputed,
		"WarningSummary":        recomputed,
		"Result":                leftOut,
		"CreatedAt":             sameForAll,
		"CompletedAt":           sameForAll,
		"DelegationID":          sameForAll,
		"WorkflowRunID":         sameForAll,
		"SessionID":             sameForAll,
		"HeadSHA":               sameForAll,
		"SourceSnapshotID":      sameForAll,
		"ReplacementScanID":     sameForAll,
		"Trigger":               sameForAll,
		"Error":                 sameForAll,
	}

	seen := map[string]bool{}
	for _, field := range reflect.VisibleFields(reflect.TypeFor[api.CodeScan]()) {
		if field.Anonymous {
			continue
		}
		name := field.Name
		seen[name] = true
		p, ok := policy[name]
		if !ok {
			t.Errorf("api.CodeScan.%s has no NarrowScan policy; decide same_for_all, recomputed, or left_out", name)
			continue
		}
		if p != sameForAll && p != recomputed && p != leftOut {
			t.Errorf("api.CodeScan.%s has invalid policy %q", name, p)
		}
	}
	for name := range policy {
		if !seen[name] {
			t.Errorf("policy table lists unknown field api.CodeScan.%s", name)
		}
	}
}
