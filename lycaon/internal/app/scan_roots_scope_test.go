package app

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordtest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func seedAppScopeTestScans(t *testing.T, ctx context.Context, sqlStore *scanbase.SQLStore, proj *project.Project, root project.Root, canonicalPath string, t0 time.Time) {
	t.Helper()
	seedScan := func(id, assessID, scanner string, target api.ScanTargetKind, targetPaths []string, baseSnap string, findings []api.SecurityFinding, warnings []api.ScanWarning, at time.Time) {
		t.Helper()
		rec := api.CodeScan{
			ID: id, AssessmentID: assessID, CanonicalPath: canonicalPath,
			SourceSnapshotID: "snap-" + id, ScannerID: scanner,
			Categories: []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity},
			Status:     api.CodeScanStatusPending, Trigger: api.ScanTriggerManual,
			TargetKind: target, TargetPaths: targetPaths,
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
			CreatedAt: at,
		}
		testutil.FailErr(t, "insert "+id, sqlStore.Runs.Insert(ctx, rec, targetPaths, baseSnap))
		claimed, err := sqlStore.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "claim "+id, err)
		if claimed == nil || claimed.ID != id {
			t.Fatalf("claimed = %+v, want %s", claimed, id)
		}
		won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{FindingsCount: len(findings), Findings: findings, Warnings: warnings})
		testutil.FailErr(t, "complete "+id, err)
		if !won {
			t.Fatalf("MarkComplete lost for %s", id)
		}
		testutil.FailErr(t, "save ingest "+id, sqlStore.Findings.SaveIngest(ctx, id, evidence.Record{
			Artifacts: map[string]any{
				"findings": findings, "findings_count": len(findings),
				"findings_stored": len(findings), "findings_merged": 0,
				"warnings": warnings,
			},
		}))
	}

	privateFinding := api.SecurityFinding{
		RuleID: "rule.secret", Level: api.FindingLevelCritical, Message: "secret finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-secret"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "private/secret.go", StartLine: 5}},
	}
	pkgFinding := api.SecurityFinding{
		RuleID: "rule.pkg", Level: api.FindingLevelHigh, Message: "pkg finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-pkg"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 10}},
	}

	partWarnings := []api.ScanWarning{
		{Kind: api.ScanWarningRuleParseError, File: "pkg/a.go", Message: "pkg warning"},
		{Kind: api.ScanWarningRuleParseError, File: ".paintedwolf/recovery/snap.go", Message: "recovery warning"},
	}

	seedScan("scan-base", "pass-base", "opengrep", api.ScanTargetFull, nil, "", []api.SecurityFinding{privateFinding}, nil, t0)
	seedScan("scan-part", "pass-part", "opengrep", api.ScanTargetPaths, []string{"pkg/a.go", ".paintedwolf/recovery/snap.go"}, "snap-scan-base", []api.SecurityFinding{pkgFinding}, partWarnings, t0.Add(time.Minute))
	seedScan("scan-zero", "assess-zero", "gitleaks", api.ScanTargetFull, nil, "", nil, nil, t0.Add(2*time.Minute))

	reqRoots := []scanbase.RequiredRoot{{
		RootID: root.ID, Incarnation: root.Incarnation(), ProjectID: proj.ID, CanonicalPath: canonicalPath,
	}}
	testutil.FailErr(t, "insert pass-base", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-base", CanonicalPath: canonicalPath, Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, RequiredRoots: reqRoots, StartOrder: 1,
	}))
	testutil.FailErr(t, "insert pass-part", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-part", CanonicalPath: canonicalPath, Scanners: []string{"opengrep", "gitleaks"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0.Add(time.Minute), RequiredRoots: reqRoots, StartOrder: 2,
	}))
	for _, link := range []struct{ passID, scanID string }{
		{"pass-base", "scan-base"},
		{"pass-part", "scan-part"},
		{"pass-part", "scan-zero"},
	} {
		testutil.FailErr(t, "bind "+link.scanID, sqlStore.FullPasses.BindFullPassScan(ctx, link.passID, link.scanID))
	}
}

func pruneAppScopeTestScan(t *testing.T, ctx context.Context, store *db.Store, projID, scanID string, at time.Time) {
	t.Helper()
	prunedAt := at.UTC().Format(time.RFC3339)
	_, err := store.ExecContext(ctx, `UPDATE code_scans SET result_json=NULL,ingest_json=NULL,guidance_json=NULL,source_snapshot_id='' WHERE id=?`, scanID)
	testutil.FailErr(t, "clear detail", err)
	_, err = store.ExecContext(ctx, `DELETE FROM scan_finding_sets WHERE scan_id=?`, scanID)
	testutil.FailErr(t, "delete finding set", err)
	_, err = store.ExecContext(ctx, `INSERT INTO history_pruned_bodies(class,owner_id,project_id,pruned_at,reason) VALUES('scan_detail',?,?,?,'retention_policy')`, scanID, projID, prunedAt)
	testutil.FailErr(t, "insert pruned marker", err)
}

func TestScanRunsStoredCountsThroughAppScope(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "scan-app-scope.db")
	projDir := t.TempDir()
	projects := project.NewSQLRegistry(store)
	proj, err := projecttest.CreateWithRoot(ctx, projects, projDir)
	testutil.FailErr(t, "create project", err)
	root := proj.Roots[0]
	canonicalPath := scanRootPath(root.Path)

	sqlStore := scanbase.NewSQLStore(store)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)
	t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	seedAppScopeTestScans(t, ctx, sqlStore, proj, root, canonicalPath, t0)

	profiles := []sandbox.ToolProfile{
		{ID: "unlimited", Tools: map[string]bool{"read": true}},
		{ID: "pkg-only", Tools: map[string]bool{"read": true}, ReadGlobs: []string{"pkg/**"}},
		{ID: "unresolved", Tools: map[string]bool{"read": true}, ReadGlobs: []string{"${missing}/**"}},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return profiles })

	roots := scanRoots{projects: projects, host: &toolhost.Runtime{Boundary: boundary}}
	prov := &scanrecords.Provider{Coordinator: coord, Passes: sqlStore.FullPasses}
	readersFor := func(profileID string) *recordrelations.Readers {
		t.Helper()
		tctx := tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "sess-app", ProjectID: proj.ID, Agent: profileID},
			Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: root.ID, Path: root.Path}}},
		}
		scope, ok := roots.scope(ctx, tctx, root.ID, "")
		if !ok {
			t.Fatalf("scanRoots.scope(%q) = false, want true", profileID)
		}
		readers := &recordrelations.Readers{}
		prov.BindRoot(readers, scope, "sess-app")
		return readers
	}

	unlimited, pkgOnly, unresolved := readersFor("unlimited"), readersFor("pkg-only"), readersFor("unresolved")
	countsSQL := "SELECT scan_id, COALESCE(CAST(findings_stored AS TEXT), '<NULL>'), COALESCE(CAST(findings_merged AS TEXT), '<NULL>') FROM scan_runs ORDER BY scan_id"
	appRow := func(out, scanID string) string {
		for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
			if strings.HasPrefix(line, scanID+"|") {
				return line
			}
		}
		return ""
	}
	hasGap := func(cov []recordrelations.CoverageEntry, reason recordrelations.IncompleteReason) bool {
		for _, c := range cov {
			if c.Reason == reason {
				return true
			}
		}
		return false
	}

	t.Run("profile without read rules retains totals while unconditional path rules still apply", func(t *testing.T) {
		out, res, err := recordtest.Query(ctx, unlimited, false, countsSQL)
		testutil.FailErr(t, "unlimited list", err)
		if got := appRow(out, "scan-part"); got != "scan-part|2|0" {
			t.Errorf("unlimited scan-part = %q, want scan-part|2|0", got)
		}
		if got := appRow(out, "scan-zero"); got != "scan-zero|0|0" {
			t.Errorf("unlimited scan-zero = %q, want scan-zero|0|0", got)
		}
		if hasGap(res.Coverage, recordrelations.ReasonWithheld) || hasGap(res.Coverage, recordrelations.ReasonNotRetained) {
			t.Errorf("unlimited counts coverage = %+v, want no gaps", res.Coverage)
		}

		pathsOut, pathsRes, err := recordtest.Query(ctx, unlimited, false, "SELECT target_paths FROM scan_runs WHERE scan_id = 'scan-part'")
		testutil.FailErr(t, "unlimited target_paths", err)
		if pathsOut != `["pkg/a.go"]` {
			t.Errorf("unlimited target_paths = %q, want [\"pkg/a.go\"] (recovery path must be filtered)", pathsOut)
		}
		if !hasGap(pathsRes.Coverage, recordrelations.ReasonWithheld) {
			t.Errorf("unlimited target_paths coverage = %+v, want withheld", pathsRes.Coverage)
		}

		covOut, covRes, err := recordtest.Query(ctx, unlimited, false, "SELECT path FROM scan_coverage WHERE scan_id = 'scan-part' ORDER BY path")
		testutil.FailErr(t, "unlimited scan_coverage", err)
		if covOut != "pkg/a.go" {
			t.Errorf("unlimited scan_coverage = %q, want pkg/a.go (recovery warning must be filtered)", covOut)
		}
		if !hasGap(covRes.Coverage, recordrelations.ReasonWithheld) {
			t.Errorf("unlimited scan_coverage coverage = %+v, want withheld", covRes.Coverage)
		}

		unknownReaders := readersFor("unknown-profile")
		if _, _, err := recordtest.Query(ctx, unknownReaders, false, countsSQL); err == nil {
			t.Errorf("unknown profile query succeeded, want error")
		}
	})

	t.Run("pkg-only and unresolved profiles stay limited", func(t *testing.T) {
		out, res, err := recordtest.Query(ctx, pkgOnly, false, countsSQL)
		testutil.FailErr(t, "pkg-only list", err)
		if got := appRow(out, "scan-part"); got != "scan-part|1|<NULL>" {
			t.Errorf("pkg-only scan-part = %q, want scan-part|1|<NULL>", got)
		}
		if !hasGap(res.Coverage, recordrelations.ReasonWithheld) {
			t.Errorf("pkg-only coverage = %+v, want withheld", res.Coverage)
		}
		unresOut, unresRes, err := recordtest.Query(ctx, unresolved, false, countsSQL)
		testutil.FailErr(t, "unresolved list", err)
		if got := appRow(unresOut, "scan-part"); got != "scan-part|0|<NULL>" {
			t.Errorf("unresolved scan-part = %q, want scan-part|0|<NULL>", got)
		}
		if !hasGap(unresRes.Coverage, recordrelations.ReasonWithheld) {
			t.Errorf("unresolved coverage = %+v, want withheld", unresRes.Coverage)
		}
	})

	pruneAppScopeTestScan(t, ctx, store, proj.ID, "scan-part", t0.Add(2*time.Hour))

	t.Run("pruned scan agrees for unlimited app profile and hides counts for pkg-only", func(t *testing.T) {
		out, _, err := recordtest.Query(ctx, unlimited, false, countsSQL)
		testutil.FailErr(t, "unlimited pruned list", err)
		if got := appRow(out, "scan-part"); got != "scan-part|2|0" {
			t.Errorf("unlimited pruned scan-part = %q, want scan-part|2|0", got)
		}
		limOut, limRes, err := recordtest.Query(ctx, pkgOnly, false, countsSQL)
		testutil.FailErr(t, "pkg-only pruned list", err)
		if got := appRow(limOut, "scan-part"); got != "scan-part|<NULL>|<NULL>" {
			t.Errorf("pkg-only pruned scan-part = %q, want scan-part|<NULL>|<NULL>", got)
		}
		if !hasGap(limRes.Coverage, recordrelations.ReasonNotRetained) {
			t.Errorf("pkg-only pruned coverage = %+v, want not_retained", limRes.Coverage)
		}
	})
}

// TestUnrestrictedProfileExcludesRecoveryPathConsistently verifies that an
// unrestricted profile with a finding in an unconditionally excluded path
// (recovery folder) gets consistent visible counts and withheld reporting across
// scan_runs, scan_totals, scan_findings, and scan_totals_for_pass, including
// the zero-visible case.
func TestUnrestrictedProfileExcludesRecoveryPathConsistently(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "scan-app-excluded-path.db")
	projDir := t.TempDir()
	projects := project.NewSQLRegistry(store)
	proj, err := projecttest.CreateWithRoot(ctx, projects, projDir)
	testutil.FailErr(t, "create project", err)
	root := proj.Roots[0]
	canonicalPath := scanRootPath(root.Path)

	sqlStore := scanbase.NewSQLStore(store)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)
	t0 := time.Date(2026, 4, 2, 14, 0, 0, 0, time.UTC)

	seedComplete := func(passID, scanID string, order int64, findings []api.SecurityFinding, at time.Time) {
		t.Helper()
		rec := api.CodeScan{
			ID: scanID, AssessmentID: passID, CanonicalPath: canonicalPath,
			SourceSnapshotID: "snap-" + scanID, ScannerID: "opengrep",
			Categories: []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity},
			Status:     api.CodeScanStatusPending, Trigger: api.ScanTriggerManual,
			TargetKind: api.ScanTargetFull,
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
			CreatedAt: at,
		}
		testutil.FailErr(t, "insert "+scanID, sqlStore.Runs.Insert(ctx, rec, nil, ""))
		claimed, err := sqlStore.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "claim "+scanID, err)
		won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{FindingsCount: len(findings), Findings: findings})
		testutil.FailErr(t, "complete "+scanID, err)
		if !won {
			t.Fatalf("MarkComplete lost for %s", scanID)
		}
		testutil.FailErr(t, "save ingest "+scanID, sqlStore.Findings.SaveIngest(ctx, scanID, evidence.Record{
			Artifacts: map[string]any{
				"findings": findings, "findings_count": len(findings),
				"findings_stored": len(findings), "findings_merged": 0,
			},
		}))
		reqRoots := []scanbase.RequiredRoot{{
			RootID: root.ID, Incarnation: root.Incarnation(), ProjectID: proj.ID, CanonicalPath: canonicalPath,
			Scanners: []string{"opengrep"},
		}}
		testutil.FailErr(t, "insert "+passID, sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
			ID: passID, CanonicalPath: canonicalPath, Scanners: []string{"opengrep"},
			Trigger: api.ScanTriggerManual, RequestedAt: at, RequiredRoots: reqRoots, StartOrder: order,
		}))
		testutil.FailErr(t, "bind "+scanID, sqlStore.FullPasses.BindFullPassScan(ctx, passID, scanID))
	}

	ordinary := api.SecurityFinding{
		RuleID: "rule.pkg", Level: api.FindingLevelHigh, Message: "pkg finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-pkg"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 10}},
	}
	excluded := api.SecurityFinding{
		RuleID: "rule.recovery", Level: api.FindingLevelHigh, Message: "recovery finding",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-rec"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: ".paintedwolf/recovery/leak.go", StartLine: 3}},
	}

	seedComplete("pass-mixed", "scan-mixed", 1, []api.SecurityFinding{ordinary, excluded}, t0)
	seedComplete("pass-zero-vis", "scan-zero-vis", 2, []api.SecurityFinding{excluded}, t0.Add(time.Minute))

	profiles := []sandbox.ToolProfile{{ID: "unlimited", Tools: map[string]bool{"read": true}}}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return profiles })

	roots := scanRoots{projects: projects, host: &toolhost.Runtime{Boundary: boundary}}
	prov := &scanrecords.Provider{Coordinator: coord, Passes: sqlStore.FullPasses}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-unlim", ProjectID: proj.ID, Agent: "unlimited"},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: root.ID, Path: root.Path}}},
	}
	scope, ok := roots.scope(ctx, tctx, root.ID, "")
	if !ok {
		t.Fatal("scanRoots.scope(unlimited) = false, want true")
	}
	readers := &recordrelations.Readers{}
	prov.BindRoot(readers, scope, "sess-unlim")

	hasWithheld := func(cov []recordrelations.CoverageEntry) bool {
		for _, c := range cov {
			if c.Reason == recordrelations.ReasonWithheld {
				return true
			}
		}
		return false
	}

	for _, tc := range []struct {
		name         string
		passID       string
		scanID       string
		wantCount    string
		wantFindings string
	}{
		{"one_ordinary_one_excluded", "pass-mixed", "scan-mixed", "1", "pkg/a.go"},
		{"zero_visible_all_excluded", "pass-zero-vis", "scan-zero-vis", "0", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runsOut, runsRes, err := recordtest.Query(ctx, readers, false,
				"SELECT COALESCE(CAST(findings_stored AS TEXT), '<NULL>'), COALESCE(CAST(findings_merged AS TEXT), '<NULL>') FROM scan_runs WHERE scan_id = '"+tc.scanID+"'")
			testutil.FailErr(t, "scan_runs", err)
			if runsOut != tc.wantCount+"|<NULL>" || !hasWithheld(runsRes.Coverage) {
				t.Errorf("scan_runs = %q coverage=%+v, want %s|<NULL> + withheld", runsOut, runsRes.Coverage, tc.wantCount)
			}

			totalsOut, totalsRes, err := recordtest.Query(ctx, readers, false,
				"SELECT COALESCE(SUM(finding_count), 0), MIN(scope_complete), MAX(withheld), MAX(is_subtotal) FROM scan_totals('"+tc.scanID+"')")
			testutil.FailErr(t, "scan_totals", err)
			if totalsOut != tc.wantCount+"|0|1|1" || !hasWithheld(totalsRes.Coverage) {
				t.Errorf("scan_totals = %q coverage=%+v, want %s|0|1|1 + withheld", totalsOut, totalsRes.Coverage, tc.wantCount)
			}

			passOut, passRes, err := recordtest.Query(ctx, readers, false,
				"SELECT COALESCE(SUM(finding_count), 0), MIN(scope_complete), MAX(withheld), MAX(is_subtotal) FROM scan_totals_for_pass('"+tc.passID+"')")
			testutil.FailErr(t, "scan_totals_for_pass", err)
			if passOut != tc.wantCount+"|0|1|1" || !hasWithheld(passRes.Coverage) {
				t.Errorf("scan_totals_for_pass = %q coverage=%+v, want %s|0|1|1 + withheld", passOut, passRes.Coverage, tc.wantCount)
			}

			findOut, findRes, err := recordtest.Query(ctx, readers, false,
				"SELECT path FROM scan_findings WHERE scan_id = '"+tc.scanID+"'")
			testutil.FailErr(t, "scan_findings", err)
			if findOut != tc.wantFindings || !hasWithheld(findRes.Coverage) {
				t.Errorf("scan_findings = %q coverage=%+v, want %q + withheld", findOut, findRes.Coverage, tc.wantFindings)
			}
		})
	}
}
