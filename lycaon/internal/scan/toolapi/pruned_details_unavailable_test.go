package toolapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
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

type prunedDetailsWire struct {
	TotalMatch         int  `json:"total_match"`
	DetailsUnavailable bool `json:"details_unavailable"`
	FindingsCount      int  `json:"findings_count"`
}

func decodePrunedDetailsWire(t *testing.T, label, raw string) (prunedDetailsWire, map[string]any) {
	t.Helper()
	var w prunedDetailsWire
	testutil.FailErr(t, "unmarshal "+label, json.Unmarshal([]byte(raw), &w))
	var m map[string]any
	testutil.FailErr(t, "unmarshal map "+label, json.Unmarshal([]byte(raw), &m))
	return w, m
}

func seedPrunedFixtureScans(t *testing.T, ctx context.Context, rawDB db.Handle, sqlStore *scanbase.SQLStore, canon string) {
	t.Helper()
	t0 := time.Date(2026, 4, 2, 22, 0, 0, 0, time.UTC)
	finding := api.SecurityFinding{
		RuleID:       "rule.pruned",
		Level:        api.FindingLevelHigh,
		Message:      "finding before retention",
		Locations:    []api.SecurityFindingLocation{{URI: "visible/main.go", StartLine: 10}},
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-pruned-1"},
	}

	insertScan := func(id, scanner string, findings []api.SecurityFinding, prune bool) {
		t.Helper()
		rec := api.CodeScan{
			ID: id, CanonicalPath: canon,
			SourceSnapshotID: "snap-1", ScannerID: scanner,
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
			CreatedAt: t0,
		}
		testutil.FailErr(t, "Insert "+id, sqlStore.Runs.Insert(ctx, rec, nil, ""))
		claimed, err := sqlStore.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "ClaimNext "+id, err)
		won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{
			FindingsCount: len(findings), Findings: findings,
		})
		testutil.FailErr(t, "MarkComplete "+id, err)
		if !won {
			t.Fatalf("MarkComplete lost for %s", id)
		}
		testutil.FailErr(t, "SaveIngest "+id, sqlStore.Findings.SaveIngest(ctx, id, evidence.Record{
			Artifacts: map[string]any{
				"findings":        findings,
				"findings_count":  len(findings),
				"findings_stored": len(findings),
				"findings_merged": 0,
			},
		}))
		if prune {
			_, err = rawDB.ExecContext(ctx, `UPDATE code_scans SET result_json = NULL, ingest_json = NULL, guidance_json = NULL WHERE id = ?`, id)
			testutil.FailErr(t, "clear detail "+id, err)
			_, err = rawDB.ExecContext(ctx, `DELETE FROM scan_finding_sets WHERE scan_id = ?`, id)
			testutil.FailErr(t, "delete finding set "+id, err)
			_, err = rawDB.ExecContext(ctx, `INSERT INTO history_pruned_bodies(class,owner_id,project_id,pruned_at,reason) VALUES('scan_detail',?,'proj-p','2026-04-02T23:05:00Z','retention_policy')`, id)
			testutil.FailErr(t, "record prune "+id, err)
		}
	}

	insertScan("scan-pruned-with-findings", "opengrep", []api.SecurityFinding{finding}, true)
	insertScan("scan-pruned-zero", "gitleaks", nil, true)
	insertScan("scan-live-with-finding", "trivy", []api.SecurityFinding{finding}, false)
}

func assertPrunedQueryPaths(t *testing.T, ctx context.Context, views ResultViews, coord scanbase.ScanCoordinator, callCtx func() (tools.ToolContext, *tools.ToolInvocationOut), profile string) {
	t.Helper()

	// 1. Single-scan scan_query (unscoped Query and queryScoped).
	t.Run("scan_query_single/"+profile, func(t *testing.T) {
		tctx, _ := callCtx()
		rawPruned, err := views.runScanQuery(ctx, map[string]any{"scan_ids": []string{"scan-pruned-with-findings"}}, tctx, coord, nil)
		testutil.FailErr(t, "query pruned", err)
		wPruned, _ := decodePrunedDetailsWire(t, "query pruned", rawPruned)
		if !wPruned.DetailsUnavailable || wPruned.TotalMatch != 0 {
			t.Fatalf("pruned scan_query (%s) = %s, want total_match=0 and details_unavailable=true", profile, rawPruned)
		}

		rawZero, err := views.runScanQuery(ctx, map[string]any{"scan_ids": []string{"scan-pruned-zero"}}, tctx, coord, nil)
		testutil.FailErr(t, "query pruned zero", err)
		wZero, mZero := decodePrunedDetailsWire(t, "query pruned zero", rawZero)
		if wZero.DetailsUnavailable || wZero.TotalMatch != 0 {
			t.Fatalf("pruned zero scan_query (%s) = %s, want plain zero without details_unavailable", profile, rawZero)
		}
		if _, present := mZero["details_unavailable"]; present {
			t.Fatalf("pruned zero scan_query (%s) unexpectedly included details_unavailable key: %s", profile, rawZero)
		}
	})

	// 2. Multi-scan queryScanPack.
	t.Run("scan_query_pack/"+profile, func(t *testing.T) {
		tctx, _ := callCtx()
		rawPrunedPack, err := views.runScanQuery(ctx, map[string]any{
			"scan_ids": []string{"scan-pruned-with-findings", "scan-pruned-zero"},
		}, tctx, coord, nil)
		testutil.FailErr(t, "query pruned pack", err)
		wPruned, _ := decodePrunedDetailsWire(t, "query pruned pack", rawPrunedPack)
		if !wPruned.DetailsUnavailable || wPruned.TotalMatch != 0 {
			t.Fatalf("pruned pack query (%s) = %s, want total_match=0 and details_unavailable=true", profile, rawPrunedPack)
		}

		rawZeroPack, err := views.runScanQuery(ctx, map[string]any{
			"scan_ids": []string{"scan-pruned-zero", "scan-live-with-finding"},
		}, tctx, coord, nil)
		testutil.FailErr(t, "query zero+live pack", err)
		wZeroLive, mZeroLive := decodePrunedDetailsWire(t, "query zero+live pack", rawZeroPack)
		if wZeroLive.DetailsUnavailable || wZeroLive.TotalMatch != 1 {
			t.Fatalf("zero+live pack query (%s) = %s, want total_match=1 without details_unavailable", profile, rawZeroPack)
		}
		if _, present := mZeroLive["details_unavailable"]; present {
			t.Fatalf("zero+live pack query (%s) unexpectedly included details_unavailable key: %s", profile, rawZeroPack)
		}
	})

	// 3. view=groups (queryFindingGroups).
	t.Run("scan_query_groups/"+profile, func(t *testing.T) {
		tctx, _ := callCtx()
		rawPrunedGroups, err := views.runScanQuery(ctx, map[string]any{
			"scan_ids": []string{"scan-pruned-with-findings"},
			"view":     "groups",
		}, tctx, coord, nil)
		testutil.FailErr(t, "query pruned groups", err)
		wPruned, _ := decodePrunedDetailsWire(t, "query pruned groups", rawPrunedGroups)
		if !wPruned.DetailsUnavailable || wPruned.TotalMatch != 0 {
			t.Fatalf("pruned groups query (%s) = %s, want total_match=0 and details_unavailable=true", profile, rawPrunedGroups)
		}

		rawZeroGroups, err := views.runScanQuery(ctx, map[string]any{
			"scan_ids": []string{"scan-pruned-zero"},
			"view":     "groups",
		}, tctx, coord, nil)
		testutil.FailErr(t, "query pruned zero groups", err)
		wZero, mZero := decodePrunedDetailsWire(t, "query pruned zero groups", rawZeroGroups)
		if wZero.DetailsUnavailable || wZero.TotalMatch != 0 {
			t.Fatalf("pruned zero groups query (%s) = %s, want plain zero without details_unavailable", profile, rawZeroGroups)
		}
		if _, present := mZero["details_unavailable"]; present {
			t.Fatalf("pruned zero groups query (%s) unexpectedly included details_unavailable key: %s", profile, rawZeroGroups)
		}
	})
}

func assertPrunedSummaryPath(t *testing.T, ctx context.Context, views ResultViews, coord scanbase.ScanCoordinator, callCtx func() (tools.ToolContext, *tools.ToolInvocationOut), profile string) {
	t.Helper()
	t.Run("scan_summary_single/"+profile, func(t *testing.T) {
		tctxPruned, outPruned := callCtx()
		rawPruned, err := views.runScanSummary(ctx, map[string]any{"scan_ids": []string{"scan-pruned-with-findings"}}, tctxPruned, coord, nil)
		testutil.FailErr(t, "summary pruned", err)
		wPruned, _ := decodePrunedDetailsWire(t, "summary pruned", rawPruned)
		if !wPruned.DetailsUnavailable {
			t.Fatalf("pruned scan_summary (%s) = %s, want details_unavailable=true", profile, rawPruned)
		}
		if profile == "limited" {
			if len(outPruned.CardFacts) != 0 {
				t.Fatalf("pruned scan_summary (%s) emitted card facts %+v, want none when counts are unknown", profile, outPruned.CardFacts)
			}
		} else {
			if len(outPruned.CardFacts) != 1 || outPruned.CardFacts[0].Count != 1 || outPruned.CardFacts[0].High != 1 {
				t.Fatalf("pruned scan_summary (%s) card facts = %+v, want stored count=1 high=1", profile, outPruned.CardFacts)
			}
		}

		tctxZero, outZero := callCtx()
		rawZero, err := views.runScanSummary(ctx, map[string]any{"scan_ids": []string{"scan-pruned-zero"}}, tctxZero, coord, nil)
		testutil.FailErr(t, "summary pruned zero", err)
		wZero, mZero := decodePrunedDetailsWire(t, "summary pruned zero", rawZero)
		if wZero.DetailsUnavailable || wZero.FindingsCount != 0 {
			t.Fatalf("pruned zero scan_summary (%s) = %s, want plain zero without details_unavailable", profile, rawZero)
		}
		if _, present := mZero["details_unavailable"]; present {
			t.Fatalf("pruned zero scan_summary (%s) unexpectedly included details_unavailable key: %s", profile, rawZero)
		}
		if len(outZero.CardFacts) != 1 || outZero.CardFacts[0].Count != 0 {
			t.Fatalf("pruned zero scan_summary (%s) card facts = %+v, want 0 findings fact", profile, outZero.CardFacts)
		}
	})
}

func TestPrunedScanMarksDetailsUnavailableAcrossAllQueryAndSummaryPaths(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "pruned-details-unavailable.db")
	sqlStore := scanbase.NewSQLStore(rawDB)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)

	rootDir := t.TempDir()
	canon, err := scanbase.CanonicalPath(rootDir)
	testutil.FailErr(t, "CanonicalPath", err)

	seedPrunedFixtureScans(t, ctx, rawDB, sqlStore, canon)

	limitedScope := CallerScope{
		Enforced: true, ProjectID: "proj-p",
		Folders: []AuthorizedFolder{{
			RootID: "root-p", Incarnation: "inc-1", CanonicalPath: canon,
			Inventory: scanfindings.InventoryScope{
				RootPath:   canon,
				Restricted: true,
				Readable:   func(rel string) bool { return strings.HasPrefix(rel, "visible/") },
			},
		}},
	}
	unlimitedScope := CallerScope{
		Enforced: true, ProjectID: "proj-p",
		Folders: []AuthorizedFolder{{
			RootID: "root-p", Incarnation: "inc-1", CanonicalPath: canon,
			Inventory: scanfindings.InventoryScope{RootPath: canon, Restricted: false},
		}},
	}

	callCtx := func() (tools.ToolContext, *tools.ToolInvocationOut) {
		out := &tools.ToolInvocationOut{}
		return tools.ToolContext{
			Source:  tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root-p", Path: rootDir, IsPrimary: true}}},
			Effects: tools.InvocationEffects{Out: out},
		}, out
	}

	for _, prof := range []struct {
		name  string
		scope *CallerScope
	}{
		{"unscoped", nil},
		{"unlimited", &unlimitedScope},
		{"limited", &limitedScope},
	} {
		views := ResultViews{Reads: sqlStore.Reads, FullPasses: sqlStore.FullPasses}
		if prof.scope != nil {
			s := *prof.scope
			views.ResolveScope = func(context.Context, tools.ToolContext) (CallerScope, error) { return s, nil }
		}
		assertPrunedQueryPaths(t, ctx, views, coord, callCtx, prof.name)
		assertPrunedSummaryPath(t, ctx, views, coord, callCtx, prof.name)
	}
}
