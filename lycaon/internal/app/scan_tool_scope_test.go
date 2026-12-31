package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubToolScannerRegistry struct{}

func (stubToolScannerRegistry) Register(scanbase.CodeScanner) error      { return nil }
func (stubToolScannerRegistry) Get(string) (scanbase.CodeScanner, error) { return nil, nil }
func (stubToolScannerRegistry) List(...api.ScanCategory) ([]scanbase.ScannerMeta, error) {
	return nil, nil
}
func (stubToolScannerRegistry) RunBest(context.Context, []api.ScanCategory, scanbase.ScanRequest) (*scanoutput.Result, error) {
	return nil, nil
}

type stubToolFullRequester struct{}

func (stubToolFullRequester) RequestFull(context.Context, string, []string, api.ScanTrigger, scanbase.FullScanContext) (scanbase.FullPass, error) {
	return scanbase.FullPass{}, nil
}

func seedScopedToolScan(
	t *testing.T,
	ctx context.Context,
	sqlStore *scanbase.SQLStore,
	id, assessID, canonicalPath, scanner string,
	findings []api.SecurityFinding,
	guidance []api.ScanGuidanceSummary,
	at time.Time,
) {
	t.Helper()
	rec := api.CodeScan{
		ID: id, AssessmentID: assessID, CanonicalPath: canonicalPath,
		SourceSnapshotID: "snap-" + assessID, ScannerID: scanner,
		Categories: []api.ScanCategory{api.ScanCategorySAST, api.ScanCategorySecurity},
		Status:     api.CodeScanStatusPending, Trigger: api.ScanTriggerManual,
		TargetKind: api.ScanTargetFull,
		ExecutionManifest: &api.ScanExecutionManifest{
			SchemaVersion: "v1", ScannerID: scanner, Engine: "test", Driver: "test",
			ScopeKind: string(scancatalog.ScopeSourceDriver), DefinitionFingerprint: strings.Repeat("a", 64),
			FingerprintScheme: api.ScanFingerprintScheme,
		},
		ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: api.ScanFingerprintScheme,
		SourceCaptureQuality: "exact", SourceAdmissionMode: string(sourcesnapshot.AdmissionScope),
		CreatedAt: at,
	}
	testutil.FailErr(t, "insert "+id, sqlStore.Runs.Insert(ctx, rec, nil, ""))
	claimed, err := sqlStore.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "claim "+id, err)
	if claimed == nil || claimed.ID != id {
		t.Fatalf("claimed = %+v, want %s", claimed, id)
	}
	won, err := sqlStore.Runs.MarkComplete(ctx, claimed, &scanoutput.Result{FindingsCount: len(findings), Findings: findings})
	testutil.FailErr(t, "complete "+id, err)
	if !won {
		t.Fatalf("MarkComplete lost for %s", id)
	}
	testutil.FailErr(t, "save ingest "+id, sqlStore.Findings.SaveIngest(ctx, id, evidence.Record{
		Artifacts: map[string]any{
			"findings": findings, "findings_count": len(findings),
			"findings_stored": len(findings), "findings_merged": 0,
			"guidance": guidance,
		},
	}))
}

type scopedToolFixture struct {
	views    scantoolapi.ResultViews
	coord    scanbase.ScanCoordinator
	worker   tools.ToolContext
	folderB  projectroot.RootRef
	store    *db.Store
	sqlStore *scanbase.SQLStore
	proj     *project.Project
	canonA   string
	t0       time.Time
	callTool func(name string, args map[string]any) (string, error)
}

func setupScopedToolFixture(t *testing.T) scopedToolFixture {
	t.Helper()
	ctx := t.Context()
	store := testdbfixture.Open(t, "scan-tool-scope.db")
	sqlStore := scanbase.NewSQLStore(store)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)

	dirA := t.TempDir()
	dirB := t.TempDir()
	dirForeign := t.TempDir()
	canonA := scanRootPath(dirA)
	canonB := scanRootPath(dirB)
	canonForeign := scanRootPath(dirForeign)

	projects := project.NewSQLRegistry(store)
	proj, err := projecttest.CreateWithRoot(ctx, projects, dirA)
	testutil.FailErr(t, "create main project", err)
	rootA := proj.Roots[0]
	rootBChange, err := projects.AttachRoot(ctx, proj.ID, project.AttachRootParams{Path: dirB, Label: "folder-b"})
	testutil.FailErr(t, "attach folder-b", err)
	rootB := *rootBChange.Added

	foreignProj, err := projecttest.CreateWithRoot(ctx, projects, dirForeign)
	testutil.FailErr(t, "create foreign project", err)
	rootForeign := foreignProj.Roots[0]

	t0 := time.Date(2026, 4, 2, 19, 0, 0, 0, time.UTC)

	findingAVisible := api.SecurityFinding{
		RuleID: "r.visible", Level: api.FindingLevelHigh, Message: "visible issue",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-vis"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "pkg/main.go", StartLine: 10}},
	}
	findingAExcluded := api.SecurityFinding{
		RuleID: "r.recovery", Level: api.FindingLevelHigh, Message: "excluded recovery issue",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-rec"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: ".paintedwolf/recovery/leak.go", StartLine: 2}},
	}
	findingB := api.SecurityFinding{
		RuleID: "r.folderb", Level: api.FindingLevelHigh, Message: "folder b secret",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-b"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "other/secret.go", StartLine: 5}},
	}
	findingForeign := api.SecurityFinding{
		RuleID: "r.foreign", Level: api.FindingLevelHigh, Message: "foreign secret",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-for"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: "foreign/secret.go", StartLine: 1}},
	}

	seedScopedToolScan(t, ctx, sqlStore, "scan-a", "assess-a", canonA, "opengrep",
		[]api.SecurityFinding{findingAVisible, findingAExcluded},
		[]api.ScanGuidanceSummary{
			{Code: "G1", RuleID: "r.visible", File: "pkg/main.go", Message: "fix visible"},
			{Code: "G2", RuleID: "r.recovery", File: ".paintedwolf/recovery/leak.go", Message: "hidden recovery advice"},
		}, t0)
	seedScopedToolScan(t, ctx, sqlStore, "scan-b", "assess-b", canonB, "opengrep",
		[]api.SecurityFinding{findingB},
		[]api.ScanGuidanceSummary{{Code: "G3", RuleID: "r.folderb", File: "other/secret.go", Message: "hidden folder-b advice"}}, t0.Add(time.Second))
	seedScopedToolScan(t, ctx, sqlStore, "scan-foreign", "assess-foreign", canonForeign, "opengrep",
		[]api.SecurityFinding{findingForeign}, nil, t0.Add(2*time.Second))

	testutil.FailErr(t, "insert pass-two", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-two", CanonicalPath: canonA, Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, StartOrder: 1,
		RequiredRoots: []scanbase.RequiredRoot{
			{RootID: rootA.ID, Incarnation: rootA.Incarnation(), ProjectID: proj.ID, CanonicalPath: canonA, Scanners: []string{"opengrep"}},
			{RootID: rootB.ID, Incarnation: rootB.Incarnation(), ProjectID: proj.ID, CanonicalPath: canonB, Scanners: []string{"opengrep"}},
		},
	}))
	bindScan := func(passID, canonPath, scanID string) {
		t.Helper()
		ts := t0.UTC().Format(time.RFC3339)
		_, err := store.ExecContext(ctx, `
			INSERT OR IGNORE INTO security_assessments (
				id, canonical_path, source_snapshot_id, required_scanners_json, is_complete,
				target_kind, target_paths_json, deleted_paths_json, trigger, created_at
			) VALUES (?, ?, 'snap-test', '["opengrep"]', 1, 'full', '[]', '[]', 'manual', ?)`,
			passID, canonPath, ts)
		testutil.FailErr(t, "insert assessment "+passID, err)
		_, err = store.ExecContext(ctx,
			`INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES (?, ?, ?)`,
			passID, scanID, ts)
		testutil.FailErr(t, "bind "+scanID+" to "+passID, err)
	}
	bindScan("pass-two", canonA, "scan-a")
	bindScan("pass-two", canonB, "scan-b")

	testutil.FailErr(t, "insert pass-foreign", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-foreign", CanonicalPath: canonForeign, Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0.Add(2 * time.Second), StartOrder: 2,
		RequiredRoots: []scanbase.RequiredRoot{
			{RootID: rootForeign.ID, Incarnation: rootForeign.Incarnation(), ProjectID: foreignProj.ID, CanonicalPath: canonForeign, Scanners: []string{"opengrep"}},
		},
	}))
	bindScan("pass-foreign", canonForeign, "scan-foreign")

	profiles := []sandbox.ToolProfile{
		{ID: "unlimited", Tools: map[string]bool{"read": true}},
		{ID: "main-only", Tools: map[string]bool{"read": true}, ReadGlobs: []string{"pkg/main.go"}},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return profiles })
	roots := scanRoots{projects: projects, host: &toolhost.Runtime{Boundary: boundary}}
	reg := tools.NewDefaultRegistry()
	views := scantoolapi.ResultViews{
		Reads:        sqlStore.Reads,
		FullPasses:   sqlStore.FullPasses,
		ResolveScope: roots.toolScope,
	}
	testutil.FailErr(t, "register scan tools", scantoolapi.RegisterScanTools(reg, coord, views, stubToolScannerRegistry{}, stubToolFullRequester{}, nil, nil, nil))

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: proj.ID, SessionID: "sess-a", Agent: "unlimited"},
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{{ID: rootA.ID, Label: "main", Path: dirA, IsPrimary: true}},
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	worker := tctx
	worker.Identity.ParentSessionID = "parent"
	worker.Source.ActiveRootID = rootA.ID
	return scopedToolFixture{
		views: views, coord: coord, worker: worker,
		folderB: projectroot.RootRef{ID: rootB.ID, Label: "folder-b", Path: dirB},
		store:   store, sqlStore: sqlStore, proj: proj, canonA: canonA, t0: t0,
		callTool: func(name string, args map[string]any) (string, error) {
			return reg.Run(ctx, name, args, tctx)
		},
	}
}

// TestScanToolsEnforceSharedCallerScope proves through the real registered
// scan_summary, scan_query, and scan_list tools (wired to scanRoots.toolScope)
// that:
//   - authorized folder scans drop unconditionally excluded findings and their guidance;
//   - explicit foreign scan IDs and unauthorized folder scan IDs are rejected;
//   - partially visible multi-folder passes keep only visible members, omit hidden
//     IDs/paths/counts/guidance, and stay distinct from a clean complete pass;
//   - unrestricted pruned scans retain stored totals.
func TestScanToolsEnforceSharedCallerScope(t *testing.T) {
	ctx := t.Context()
	f := setupScopedToolFixture(t)
	callTool := f.callTool

	// 1. Single-scan scan_summary narrows excluded finding and hidden guidance.
	sumRaw, err := callTool("scan_summary", map[string]any{"scan_ids": []string{"scan-a"}, "view": "full"})
	testutil.FailErr(t, "scan_summary scan-a", err)
	if strings.Contains(sumRaw, "recovery/leak.go") || strings.Contains(sumRaw, "hidden recovery advice") {
		t.Fatalf("scan_summary leaked excluded finding/guidance: %s", sumRaw)
	}
	var sumRec api.CodeScan
	testutil.FailErr(t, "unmarshal scan_summary", json.Unmarshal([]byte(sumRaw), &sumRec))
	if sumRec.FindingsCount != 1 {
		t.Fatalf("scan_summary FindingsCount = %d, want 1", sumRec.FindingsCount)
	}

	// 2. Explicit foreign scan ID and unmounted folder-B scan ID are rejected.
	for _, denied := range []string{"scan-foreign", "scan-b"} {
		if _, err := callTool("scan_summary", map[string]any{"scan_ids": []string{denied}}); err == nil {
			t.Fatalf("scan_summary(%s) succeeded, want rejection", denied)
		}
		if _, err := callTool("scan_query", map[string]any{"scan_ids": []string{denied}}); err == nil {
			t.Fatalf("scan_query(%s) succeeded, want rejection", denied)
		}
	}

	// 3. Single-scan scan_query (coord.Query path) narrows excluded finding & guidance.
	queryRaw, err := callTool("scan_query", map[string]any{"scan_ids": []string{"scan-a"}})
	testutil.FailErr(t, "scan_query scan-a", err)
	if strings.Contains(queryRaw, "recovery/leak.go") || strings.Contains(queryRaw, "hidden recovery advice") {
		t.Fatalf("scan_query leaked excluded finding/guidance: %s", queryRaw)
	}
	var qResp api.ScanQueryResponse
	testutil.FailErr(t, "unmarshal scan_query", json.Unmarshal([]byte(queryRaw), &qResp))
	if qResp.TotalMatch != 1 || len(qResp.Findings) != 1 || qResp.Findings[0].RuleID != "r.visible" {
		t.Fatalf("scan_query unexpected response: %+v", qResp)
	}

	// 4. Partially visible two-folder pass (FullPassReceipt) keeps only folder A,
	// omits scan-b ID/paths/counts/guidance, and marks withheld/partial.
	passRaw, err := callTool("scan_summary", map[string]any{"pass_id": "pass-two", "view": "full"})
	testutil.FailErr(t, "scan_summary pass-two", err)
	for _, secret := range []string{"scan-b", "other/secret.go", "hidden folder-b advice", "recovery/leak.go", "hidden recovery advice"} {
		if strings.Contains(passRaw, secret) {
			t.Fatalf("FullPassReceipt leaked %q: %s", secret, passRaw)
		}
	}
	var passReceipt scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "unmarshal pass receipt", json.Unmarshal([]byte(passRaw), &passReceipt))
	if len(passReceipt.ScanIDs) != 1 || passReceipt.ScanIDs[0] != "scan-a" {
		t.Fatalf("FullPassReceipt scan_ids = %v, want [scan-a]", passReceipt.ScanIDs)
	}
	if passReceipt.FindingsCount != 1 || !passReceipt.Withheld || passReceipt.CoverageStatus == api.ScanCoverageComplete {
		t.Fatalf("FullPassReceipt scope mismatch: count=%d withheld=%v cov=%q msg=%q",
			passReceipt.FindingsCount, passReceipt.Withheld, passReceipt.CoverageStatus, passReceipt.Message)
	}

	// 5. Foreign pass ID is rejected.
	if _, err := callTool("scan_summary", map[string]any{"pass_id": "pass-foreign"}); err == nil {
		t.Fatal("scan_summary(pass-foreign) succeeded, want rejection")
	}

	// 6. Unrestricted pruned scan retains stored totals.
	seedScopedToolScan(t, ctx, f.sqlStore, "scan-pruned", "pass-pruned", f.canonA, "gitleaks",
		[]api.SecurityFinding{
			{RuleID: "r.p1", Level: api.FindingLevelHigh, Message: "p1", Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-p1"}, Tool: api.ToolDescriptor{DriverID: "gitleaks"}, Locations: []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}}},
			{RuleID: "r.p2", Level: api.FindingLevelHigh, Message: "p2", Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-p2"}, Tool: api.ToolDescriptor{DriverID: "gitleaks"}, Locations: []api.SecurityFindingLocation{{URI: "pkg/b.go", StartLine: 2}}},
		}, nil, f.t0.Add(3*time.Second))
	_, err = f.store.ExecContext(ctx, `UPDATE code_scans SET result_json = NULL, ingest_json = NULL, guidance_json = NULL WHERE id = 'scan-pruned'`)
	testutil.FailErr(t, "clear pruned detail", err)
	_, err = f.store.ExecContext(ctx, `DELETE FROM scan_finding_sets WHERE scan_id = 'scan-pruned'`)
	testutil.FailErr(t, "delete pruned finding set", err)
	_, err = f.store.ExecContext(ctx, `INSERT INTO history_pruned_bodies(class,owner_id,project_id,pruned_at,reason) VALUES('scan_detail','scan-pruned',?,'2026-04-02T19:05:00Z','retention_policy')`, f.proj.ID)
	testutil.FailErr(t, "insert pruned marker", err)

	prunedRaw, err := callTool("scan_summary", map[string]any{"scan_ids": []string{"scan-pruned"}})
	testutil.FailErr(t, "scan_summary scan-pruned", err)
	var prunedRec api.CodeScan
	testutil.FailErr(t, "unmarshal pruned summary", json.Unmarshal([]byte(prunedRaw), &prunedRec))
	if (prunedRec.FindingsStored == nil || *prunedRec.FindingsStored != 2) && prunedRec.FindingsCount != 2 {
		t.Fatalf("unrestricted pruned scan lost stored totals: count=%d stored=%v", prunedRec.FindingsCount, prunedRec.FindingsStored)
	}

	// 7. scan_list exposes only caller-visible scans with narrowed counts and omits hidden/foreign scans and guidance.
	listRaw, err := callTool("scan_list", map[string]any{"limit": 10})
	testutil.FailErr(t, "scan_list", err)
	for _, secret := range []string{"scan-b", "scan-foreign", "recovery/leak.go", "hidden recovery advice", "other/secret.go", "hidden folder-b advice"} {
		if strings.Contains(listRaw, secret) {
			t.Fatalf("scan_list leaked %q: %s", secret, listRaw)
		}
	}
	var listed scantoolapi.ListScansResponse
	testutil.FailErr(t, "unmarshal scan_list", json.Unmarshal([]byte(listRaw), &listed))
	if listed.Count != 2 || len(listed.Scans) != 2 {
		t.Fatalf("scan_list count=%d len=%d, want 2 (scan-a and scan-pruned): %+v", listed.Count, len(listed.Scans), listed.Scans)
	}
	byID := make(map[string]api.CodeScan, len(listed.Scans))
	for _, sc := range listed.Scans {
		byID[sc.ID] = sc
	}
	listA, okA := byID["scan-a"]
	if !okA || listA.FindingsCount != 1 || len(listA.Guidance) != 0 {
		t.Fatalf("scan_list scan-a = %+v (ok=%v), want FindingsCount=1 and no guidance", listA, okA)
	}
	listPruned, okPruned := byID["scan-pruned"]
	if !okPruned || ((listPruned.FindingsStored == nil || *listPruned.FindingsStored != 2) && listPruned.FindingsCount != 2) {
		t.Fatalf("scan_list scan-pruned = %+v (ok=%v), want stored total 2", listPruned, okPruned)
	}
}

// TestScanToolsRejectChangedRootIncarnationAloneAndAlongsideVisibleMember
// proves that ScopeFullPass uses the same (project, root, incarnation) identity
// rule as SQL: after a root at the same path changes incarnation, an old pass
// over that root is rejected when alone and omitted with a gap (and no old scan
// IDs or counts) when alongside a currently visible member.
func TestScanToolsRejectChangedRootIncarnationAloneAndAlongsideVisibleMember(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "scan-tool-incarnation.db")
	sqlStore := scanbase.NewSQLStore(store)
	coord := scanbase.NewCoordinator(sqlStore, nil, nil)

	dirA := t.TempDir()
	dirB := t.TempDir()
	canonA := scanRootPath(dirA)
	canonB := scanRootPath(dirB)

	projects := project.NewSQLRegistry(store)
	proj, err := projecttest.CreateWithRoot(ctx, projects, dirA)
	testutil.FailErr(t, "create project", err)
	rootA := proj.Roots[0]
	rootBChange, err := projects.AttachRoot(ctx, proj.ID, project.AttachRootParams{Path: dirB, Label: "folder-b"})
	testutil.FailErr(t, "attach folder-b", err)
	rootB := *rootBChange.Added
	t0 := time.Date(2026, 4, 2, 20, 0, 0, 0, time.UTC)

	seedScopedToolScan(t, ctx, sqlStore, "scan-a-live", "assess-a-live", canonA, "opengrep",
		[]api.SecurityFinding{{
			RuleID: "r.live", Level: api.FindingLevelHigh, Message: "live finding",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-live"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/live.go", StartLine: 1}},
		}}, nil, t0)
	seedScopedToolScan(t, ctx, sqlStore, "scan-b-stale", "assess-b-stale", canonB, "opengrep",
		[]api.SecurityFinding{{
			RuleID: "r.stale", Level: api.FindingLevelHigh, Message: "stale incarnation finding",
			Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-stale"},
			Tool:         api.ToolDescriptor{DriverID: "opengrep"},
			Locations:    []api.SecurityFindingLocation{{URI: "pkg/stale.go", StartLine: 1}},
		}}, nil, t0.Add(time.Second))

	bindScan := func(passID, canonPath, scanID string) {
		t.Helper()
		ts := t0.UTC().Format(time.RFC3339)
		_, err := store.ExecContext(ctx, `
			INSERT OR IGNORE INTO security_assessments (
				id, canonical_path, source_snapshot_id, required_scanners_json, is_complete,
				target_kind, target_paths_json, deleted_paths_json, trigger, created_at
			) VALUES (?, ?, 'snap-test', '["opengrep"]', 1, 'full', '[]', '[]', 'manual', ?)`,
			passID, canonPath, ts)
		testutil.FailErr(t, "insert assessment "+passID, err)
		_, err = store.ExecContext(ctx,
			`INSERT OR IGNORE INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES (?, ?, ?)`,
			passID, scanID, ts)
		testutil.FailErr(t, "bind "+scanID+" to "+passID, err)
	}

	staleInc := rootB.Incarnation() + "-old"
	// Pass 1: stale incarnation at folder B alone.
	testutil.FailErr(t, "insert pass-stale-alone", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-stale-alone", CanonicalPath: canonB, Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0, StartOrder: 1,
		RequiredRoots: []scanbase.RequiredRoot{
			{RootID: rootB.ID, Incarnation: staleInc, ProjectID: proj.ID, CanonicalPath: canonB, Scanners: []string{"opengrep"}},
		},
	}))
	bindScan("pass-stale-alone", canonB, "scan-b-stale")

	// Pass 2: live folder A alongside stale incarnation at folder B.
	testutil.FailErr(t, "insert pass-mixed-inc", sqlStore.FullPasses.InsertFullPass(ctx, scanbase.FullPassDraft{
		ID: "pass-mixed-inc", CanonicalPath: canonA, Scanners: []string{"opengrep"},
		Trigger: api.ScanTriggerManual, RequestedAt: t0.Add(time.Minute), StartOrder: 2,
		RequiredRoots: []scanbase.RequiredRoot{
			{RootID: rootA.ID, Incarnation: rootA.Incarnation(), ProjectID: proj.ID, CanonicalPath: canonA, Scanners: []string{"opengrep"}},
			{RootID: rootB.ID, Incarnation: staleInc, ProjectID: proj.ID, CanonicalPath: canonB, Scanners: []string{"opengrep"}},
		},
	}))
	bindScan("pass-mixed-inc", canonA, "scan-a-live")
	bindScan("pass-mixed-inc", canonB, "scan-b-stale")

	profiles := []sandbox.ToolProfile{{ID: "unlimited", Tools: map[string]bool{"read": true}}}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return profiles })
	roots := scanRoots{projects: projects, host: &toolhost.Runtime{Boundary: boundary}}
	reg := tools.NewDefaultRegistry()
	views := scantoolapi.ResultViews{Reads: sqlStore.Reads, FullPasses: sqlStore.FullPasses, ResolveScope: roots.toolScope}
	testutil.FailErr(t, "register scan tools", scantoolapi.RegisterScanTools(reg, coord, views, stubToolScannerRegistry{}, stubToolFullRequester{}, nil, nil, nil))

	// Both folder A and folder B (current incarnation) are mounted.
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: proj.ID, SessionID: "sess-inc", Agent: "unlimited"},
		Source: tools.InvocationSource{
			Roots: []projectroot.RootRef{
				{ID: rootA.ID, Label: "main", Path: dirA, IsPrimary: true},
				{ID: rootB.ID, Label: "folder-b", Path: dirB},
			},
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// (a) Changed root alone must be rejected as not found.
	if _, err := reg.Run(ctx, "scan_summary", map[string]any{"pass_id": "pass-stale-alone"}, tctx); err == nil {
		t.Fatal("scan_summary(pass-stale-alone) succeeded, want rejection for stale root incarnation")
	}

	// (b) Changed root alongside a visible member keeps only folder A, omits
	// scan-b-stale ID/counts/findings, and reports withheld/partial.
	mixedRaw, err := reg.Run(ctx, "scan_summary", map[string]any{"pass_id": "pass-mixed-inc", "view": "full"}, tctx)
	testutil.FailErr(t, "scan_summary pass-mixed-inc", err)
	if strings.Contains(mixedRaw, "scan-b-stale") || strings.Contains(mixedRaw, "pkg/stale.go") {
		t.Fatalf("pass-mixed-inc leaked stale incarnation member: %s", mixedRaw)
	}
	var receipt scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "unmarshal mixed receipt", json.Unmarshal([]byte(mixedRaw), &receipt))
	if len(receipt.ScanIDs) != 1 || receipt.ScanIDs[0] != "scan-a-live" {
		t.Fatalf("pass-mixed-inc scan_ids = %v, want [scan-a-live]", receipt.ScanIDs)
	}
	if receipt.FindingsCount != 1 || !receipt.Withheld || receipt.CoverageStatus == api.ScanCoverageComplete {
		t.Fatalf("pass-mixed-inc scope mismatch: count=%d withheld=%v cov=%q",
			receipt.FindingsCount, receipt.Withheld, receipt.CoverageStatus)
	}
}

func TestWorkerDigestsUseScanToolScope(t *testing.T) {
	ctx := t.Context()
	f := setupScopedToolFixture(t)
	testdbseed.InsertWorkflowRun(t, f.store, "run", "parent", f.proj.ID)
	const other = "pkg/main.go "
	seedScopedToolScan(t, ctx, f.sqlStore, "scan-spaced", "assess-spaced", f.canonA, "opengrep", []api.SecurityFinding{{
		RuleID: "r.spaced", Level: api.FindingLevelHigh, Message: "different file",
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-spaced"},
		Tool:         api.ToolDescriptor{DriverID: "opengrep"},
		Locations:    []api.SecurityFindingLocation{{URI: other, StartLine: 1}},
	}}, nil, f.t0.Add(2*time.Minute))
	testutil.FailErr(t, "insert pending scan of withheld path", f.sqlStore.Runs.Insert(ctx, api.CodeScan{
		ID: "hidden-path", CanonicalPath: f.canonA, ScannerID: "opengrep",
		Categories: []api.ScanCategory{api.ScanCategorySAST}, Status: api.CodeScanStatusPending, CreatedAt: f.t0.Add(time.Minute),
	}, []string{other}, ""))
	for _, id := range []string{"scan-a", "scan-b", "scan-foreign", "scan-spaced", "hidden-path"} {
		testutil.FailErr(t, "bind "+id, f.sqlStore.Runs.BindWorkflowRun(ctx, id, "run"))
	}
	restricted := f.worker
	restricted.Identity.Agent = "main-only"
	reader, err := f.views.WorkerScans(ctx, restricted, f.coord)
	testutil.FailErr(t, "resolve worker", err)
	ambient, err := scanbase.WorkerScanDigest(ctx, reader, f.canonA)
	testutil.FailErr(t, "ambient scan", err)
	if len(ambient) != 1 {
		t.Fatalf("ambient evidence = %v", ambient)
	}
	var evidence struct {
		Summary api.BoardScanSummary `json:"summary"`
		IDs     []string             `json:"scan_ids"`
		Paths   []string             `json:"sample_paths"`
	}
	testutil.FailErr(t, "decode ambient", json.Unmarshal([]byte(ambient[0]), &evidence))
	if len(evidence.IDs) != 1 || evidence.IDs[0] != "scan-a" || evidence.Summary.FindingsCount != 1 ||
		len(evidence.Paths) != 1 || evidence.Paths[0] != "pkg/main.go" || evidence.Summary.CoverageStatus != api.ScanCoveragePartial {
		t.Fatalf("ambient evidence crossed scope: %+v", evidence)
	}
	hidden, err := scanbase.WorkerScanDigest(ctx, reader, f.folderB.Path)
	testutil.FailErr(t, "other folder", err)
	if len(hidden) != 0 {
		t.Fatalf("ambient evidence from a different folder = %v", hidden)
	}
	lines, err := scanbase.WorkflowWorkerScanDigest(ctx, reader, "run")
	testutil.FailErr(t, "workflow scans", err)
	if len(lines) != 1 {
		t.Fatalf("workflow evidence = %v", lines)
	}
	var run struct {
		Bound []string `json:"bound_scan_ids"`
		IDs   []string `json:"scan_ids"`
		Scans []struct {
			ID       string `json:"scan_id"`
			Findings int    `json:"findings_count"`
		} `json:"scans"`
		Omitted int `json:"omitted_scans"`
	}
	testutil.FailErr(t, "decode workflow", json.Unmarshal([]byte(lines[0]), &run))
	if len(run.IDs) != 1 || run.IDs[0] != "scan-a" || len(run.Bound) != 1 || run.Bound[0] != "scan-a" ||
		len(run.Scans) != 1 || run.Scans[0].ID != "scan-a" || run.Scans[0].Findings != 1 || run.Omitted != 0 {
		t.Fatalf("workflow evidence crossed scope: %+v", run)
	}
	unrestricted, err := f.views.WorkerScans(ctx, f.worker, f.coord)
	testutil.FailErr(t, "resolve unrestricted worker", err)
	unfiltered, err := scanbase.WorkerScanDigest(ctx, unrestricted, f.canonA)
	testutil.FailErr(t, "ambient scan without globs", err)
	if len(unfiltered) != 1 {
		t.Fatalf("unrestricted evidence = %v", unfiltered)
	}
	var exact struct {
		IDs   []string `json:"scan_ids"`
		Paths []string `json:"sample_paths"`
	}
	testutil.FailErr(t, "decode unfiltered evidence", json.Unmarshal([]byte(unfiltered[0]), &exact))
	if len(exact.IDs) != 1 || exact.IDs[0] != "scan-spaced" || len(exact.Paths) != 1 || exact.Paths[0] != other {
		t.Fatalf("unrestricted worker lost the exact path: %+v", exact)
	}
	// A worker reads the scans of every folder in its workspace, not only of its own.
	both := f.worker
	both.Source.Roots = append(slices.Clone(both.Source.Roots), f.folderB)
	reader, err = f.views.WorkerScans(ctx, both, f.coord)
	testutil.FailErr(t, "resolve worker with both folders", err)
	sibling, err := scanbase.WorkerScanDigest(ctx, reader, f.folderB.Path)
	testutil.FailErr(t, "sibling folder", err)
	if len(sibling) != 1 {
		t.Fatalf("sibling evidence = %v", sibling)
	}
	testutil.FailErr(t, "decode sibling evidence", json.Unmarshal([]byte(sibling[0]), &exact))
	if len(exact.IDs) != 1 || exact.IDs[0] != "scan-b" || len(exact.Paths) != 1 || exact.Paths[0] != "other/secret.go" {
		t.Fatalf("worker lost the scan of a folder it reads: %+v", exact)
	}
	f.views.ResolveScope = nil
	if reader, err := f.views.WorkerScans(ctx, f.worker, f.coord); err != nil || reader != nil {
		t.Fatalf("worker received evidence without a resolver: %v, %v", reader, err)
	}
}
