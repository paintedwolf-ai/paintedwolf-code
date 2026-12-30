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

func TestPrunedScanMarksDetailsUnavailableAcrossAllQueryAndSummaryPaths(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "pruned-details-unavailable.db")
	sqlStore := scanbase.NewSQLStore(rawDB)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)

	rootDir := t.TempDir()
	canon, err := scanbase.CanonicalPath(rootDir)
	testutil.FailErr(t, "CanonicalPath", err)

	t0 := time.Date(2026, 4, 2, 22, 0, 0, 0, time.UTC)
	ts := t0.Format(time.RFC3339)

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
			ExecutionManifest: &api.ScanExecutionManifest{
				SchemaVersion: "v1", ScannerID: scanner, Engine: "test", Driver: "test",
				ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
				FingerprintScheme: api.ScanFingerprintScheme,
			},
			ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: api.ScanFingerprintScheme,
			SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope),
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
	_ = ts

	makeViews := func(scope *CallerScope) ResultViews {
		v := ResultViews{Reads: sqlStore.Reads, FullPasses: sqlStore.FullPasses}
		if scope != nil {
			s := *scope
			v.ResolveScope = func(context.Context, tools.ToolContext) (CallerScope, error) { return s, nil }
		}
		return v
	}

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

	type detailsWire struct {
		TotalMatch         int  `json:"total_match"`
		DetailsUnavailable bool `json:"details_unavailable"`
		FindingsCount      int  `json:"findings_count"`
	}

	decodeWire := func(t *testing.T, label, raw string) (detailsWire, map[string]any) {
		t.Helper()
		var w detailsWire
		testutil.FailErr(t, "unmarshal "+label, json.Unmarshal([]byte(raw), &w))
		var m map[string]any
		testutil.FailErr(t, "unmarshal map "+label, json.Unmarshal([]byte(raw), &m))
		return w, m
	}

	callCtx := func() (tools.ToolContext, *tools.ToolInvocationOut) {
		out := &tools.ToolInvocationOut{}
		return tools.ToolContext{
			Source:  tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root-p", Path: rootDir, IsPrimary: true}}},
			Effects: tools.InvocationEffects{Out: out},
		}, out
	}

	profiles := []struct {
		name  string
		scope *CallerScope
	}{
		{"unscoped", nil},
		{"unlimited", &unlimitedScope},
		{"limited", &limitedScope},
	}

	for _, prof := range profiles {
		views := makeViews(prof.scope)

		// 1. Single-scan scan_query (unscoped Query and queryScoped).
		t.Run("scan_query_single/"+prof.name, func(t *testing.T) {
			tctx, _ := callCtx()
			rawPruned, err := views.runScanQuery(ctx, map[string]any{"scan_ids": []string{"scan-pruned-with-findings"}}, tctx, coord, nil)
			testutil.FailErr(t, "query pruned", err)
			wPruned, _ := decodeWire(t, "query pruned", rawPruned)
			if !wPruned.DetailsUnavailable || wPruned.TotalMatch != 0 {
				t.Fatalf("pruned scan_query (%s) = %s, want total_match=0 and details_unavailable=true", prof.name, rawPruned)
			}

			rawZero, err := views.runScanQuery(ctx, map[string]any{"scan_ids": []string{"scan-pruned-zero"}}, tctx, coord, nil)
			testutil.FailErr(t, "query pruned zero", err)
			wZero, mZero := decodeWire(t, "query pruned zero", rawZero)
			if wZero.DetailsUnavailable || wZero.TotalMatch != 0 {
				t.Fatalf("pruned zero scan_query (%s) = %s, want plain zero without details_unavailable", prof.name, rawZero)
			}
			if _, present := mZero["details_unavailable"]; present {
				t.Fatalf("pruned zero scan_query (%s) unexpectedly included details_unavailable key: %s", prof.name, rawZero)
			}
		})

		// 2. Multi-scan queryScanPack.
		t.Run("scan_query_pack/"+prof.name, func(t *testing.T) {
			tctx, _ := callCtx()
			rawPrunedPack, err := views.runScanQuery(ctx, map[string]any{
				"scan_ids": []string{"scan-pruned-with-findings", "scan-pruned-zero"},
			}, tctx, coord, nil)
			testutil.FailErr(t, "query pruned pack", err)
			wPruned, _ := decodeWire(t, "query pruned pack", rawPrunedPack)
			if !wPruned.DetailsUnavailable || wPruned.TotalMatch != 0 {
				t.Fatalf("pruned pack query (%s) = %s, want total_match=0 and details_unavailable=true", prof.name, rawPrunedPack)
			}

			rawZeroPack, err := views.runScanQuery(ctx, map[string]any{
				"scan_ids": []string{"scan-pruned-zero", "scan-live-with-finding"},
			}, tctx, coord, nil)
			testutil.FailErr(t, "query zero+live pack", err)
			wZeroLive, mZeroLive := decodeWire(t, "query zero+live pack", rawZeroPack)
			if wZeroLive.DetailsUnavailable || wZeroLive.TotalMatch != 1 {
				t.Fatalf("zero+live pack query (%s) = %s, want total_match=1 without details_unavailable", prof.name, rawZeroPack)
			}
			if _, present := mZeroLive["details_unavailable"]; present {
				t.Fatalf("zero+live pack query (%s) unexpectedly included details_unavailable key: %s", prof.name, rawZeroPack)
			}
		})

		// 3. view=groups (queryFindingGroups).
		t.Run("scan_query_groups/"+prof.name, func(t *testing.T) {
			tctx, _ := callCtx()
			rawPrunedGroups, err := views.runScanQuery(ctx, map[string]any{
				"scan_ids": []string{"scan-pruned-with-findings"},
				"view":     "groups",
			}, tctx, coord, nil)
			testutil.FailErr(t, "query pruned groups", err)
			wPruned, _ := decodeWire(t, "query pruned groups", rawPrunedGroups)
			if !wPruned.DetailsUnavailable || wPruned.TotalMatch != 0 {
				t.Fatalf("pruned groups query (%s) = %s, want total_match=0 and details_unavailable=true", prof.name, rawPrunedGroups)
			}

			rawZeroGroups, err := views.runScanQuery(ctx, map[string]any{
				"scan_ids": []string{"scan-pruned-zero"},
				"view":     "groups",
			}, tctx, coord, nil)
			testutil.FailErr(t, "query pruned zero groups", err)
			wZero, mZero := decodeWire(t, "query pruned zero groups", rawZeroGroups)
			if wZero.DetailsUnavailable || wZero.TotalMatch != 0 {
				t.Fatalf("pruned zero groups query (%s) = %s, want plain zero without details_unavailable", prof.name, rawZeroGroups)
			}
			if _, present := mZero["details_unavailable"]; present {
				t.Fatalf("pruned zero groups query (%s) unexpectedly included details_unavailable key: %s", prof.name, rawZeroGroups)
			}
		})

		// 4. Single-scan scan_summary + stateFindings card.
		t.Run("scan_summary_single/"+prof.name, func(t *testing.T) {
			tctxPruned, outPruned := callCtx()
			rawPruned, err := views.runScanSummary(ctx, map[string]any{"scan_ids": []string{"scan-pruned-with-findings"}}, tctxPruned, coord, nil)
			testutil.FailErr(t, "summary pruned", err)
			wPruned, _ := decodeWire(t, "summary pruned", rawPruned)
			if !wPruned.DetailsUnavailable {
				t.Fatalf("pruned scan_summary (%s) = %s, want details_unavailable=true", prof.name, rawPruned)
			}
			if prof.name == "limited" {
				if len(outPruned.CardFacts) != 0 {
					t.Fatalf("pruned scan_summary (%s) emitted card facts %+v, want none when counts are unknown", prof.name, outPruned.CardFacts)
				}
			} else {
				if len(outPruned.CardFacts) != 1 || outPruned.CardFacts[0].Count != 1 || outPruned.CardFacts[0].High != 1 {
					t.Fatalf("pruned scan_summary (%s) card facts = %+v, want stored count=1 high=1", prof.name, outPruned.CardFacts)
				}
			}

			tctxZero, outZero := callCtx()
			rawZero, err := views.runScanSummary(ctx, map[string]any{"scan_ids": []string{"scan-pruned-zero"}}, tctxZero, coord, nil)
			testutil.FailErr(t, "summary pruned zero", err)
			wZero, mZero := decodeWire(t, "summary pruned zero", rawZero)
			if wZero.DetailsUnavailable || wZero.FindingsCount != 0 {
				t.Fatalf("pruned zero scan_summary (%s) = %s, want plain zero without details_unavailable", prof.name, rawZero)
			}
			if _, present := mZero["details_unavailable"]; present {
				t.Fatalf("pruned zero scan_summary (%s) unexpectedly included details_unavailable key: %s", prof.name, rawZero)
			}
			if len(outZero.CardFacts) != 1 || outZero.CardFacts[0].Count != 0 {
				t.Fatalf("pruned zero scan_summary (%s) card facts = %+v, want 0 findings fact", prof.name, outZero.CardFacts)
			}
		})
	}
}
