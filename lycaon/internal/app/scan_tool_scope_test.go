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
	"github.com/lycaon/lycaon/internal/scan/access"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	scans    func(tools.ToolContext) scanbase.WorkerScanLister
	worker   tools.ToolContext
	folderB  projectroot.RootRef
	store    *db.Store
	sqlStore *scanbase.SQLStore
	proj     *project.Project
	canonA   string
	t0       time.Time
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

	profiles := []sandbox.ToolProfile{
		{ID: "unlimited", Tools: map[string]bool{"read": true}},
		{ID: "main-only", Tools: map[string]bool{"read": true}, ReadGlobs: []string{"pkg/main.go"}},
	}
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true}, profiles)
	boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return profiles })
	roots := scanRoots{projects: projects, host: &toolhost.Runtime{Boundary: boundary}}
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
		scans: func(tctx tools.ToolContext) scanbase.WorkerScanLister {
			scope, err := roots.toolScope(ctx, tctx)
			testutil.FailErr(t, "resolve what the worker reads", err)
			return access.WorkerScans{Scope: scope, Coordinator: coord, Passes: sqlStore.FullPasses}
		},
		worker:  worker,
		folderB: projectroot.RootRef{ID: rootB.ID, Label: "folder-b", Path: dirB},
		store:   store, sqlStore: sqlStore, proj: proj, canonA: canonA, t0: t0,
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
	reader := f.scans(restricted)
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
	unfiltered, err := scanbase.WorkerScanDigest(ctx, f.scans(f.worker), f.canonA)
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
	sibling, err := scanbase.WorkerScanDigest(ctx, f.scans(both), f.folderB.Path)
	testutil.FailErr(t, "sibling folder", err)
	if len(sibling) != 1 {
		t.Fatalf("sibling evidence = %v", sibling)
	}
	testutil.FailErr(t, "decode sibling evidence", json.Unmarshal([]byte(sibling[0]), &exact))
	if len(exact.IDs) != 1 || exact.IDs[0] != "scan-b" || len(exact.Paths) != 1 || exact.Paths[0] != "other/secret.go" {
		t.Fatalf("worker lost the scan of a folder it reads: %+v", exact)
	}
}
