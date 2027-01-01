package security

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

const BundledScannerWaitBudget = 5 * time.Minute

// BackgroundSettleBudget bounds background drains after project attachment or
// removal. The behavior suite runs alongside dozens of parallel package tests
// under -race, so those drains contend for CPU and can exceed a tight bound;
// the budget absorbs that load while remaining a bounded deadlock guard.
const BackgroundSettleBudget = 2 * time.Minute

type staticHeadSHA struct {
	sha string
}

func (s staticHeadSHA) HeadSHA(context.Context, string) (string, error) {
	return s.sha, nil
}

func commitSecurityLanding(t *testing.T, sqlDB db.Handle, projectDir, delegationID string) (*scan.SQLStore, wire.CodeScan) {
	t.Helper()
	jobID := uuid.NewString()
	testdbseed.InsertProject(t, sqlDB, testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, sqlDB, "sess-closeout", testdbseed.DefaultProjectID)
	workerStore := worker.NewSQLStore(sqlDB)
	testutil.FailErr(t, "InsertTask", workerStore.InsertTask(t.Context(), wire.WorkerTask{
		ID: jobID, Prompt: "security fixture", Brief: "security fixture",
		ProjectID: testdbseed.DefaultProjectID, WorkspacePath: projectDir,
		ParentSessionID: "sess-closeout",
		DelegationID:    delegationID, AgentType: "implementer", ExecutionTarget: wire.ExecutionTargetLocal,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite}, Status: wire.WorkerStatusComplete,
	}))
	branch := enginepaths.JobBranchDir(enginepaths.WorkerBranchesRootUnder(testbaseline.DataDir(t, sqlDB)), projectDir, jobID)
	bound, err := workerStore.SetWorkerWorkspace(t.Context(), jobID, branch, testbaseline.Durable(t, "root", sqlDB, jobID, t.TempDir()))
	testutil.FailErr(t, "SetWorkerWorkspace", err)
	if !bound {
		t.Fatal("expected workspace root CAS to win on a fresh job")
	}
	testdbseed.SetWorkerMergeStatus(t, sqlDB, jobID, wire.WorkerMergeStatusPending)
	token, claimed, err := workerStore.BeginMergeApply(t.Context(), jobID)
	testutil.FailErr(t, "BeginMergeApply", err)
	if !claimed {
		t.Fatal("expected merge apply claim on a pending overlay")
	}
	plan := obligation.Plan{
		ID: uuid.NewString(), ScanID: uuid.NewString(), AssessmentID: uuid.NewString(), WorkerJobID: jobID, CanonicalPath: projectDir,
		SessionID: "sess-closeout", DelegationID: delegationID, ScannerID: "sast-one", ChangedPaths: []string{"main.go"},
		ExecutionManifest: wire.ScanExecutionManifest{
			SchemaVersion: "v1", ScannerID: "sast-one", Engine: "security-test", Driver: "security-test",
			ScopeKind: "source_driver", DefinitionFingerprint: strings.Repeat("a", 64),
			FingerprintScheme: wire.ScanFingerprintScheme,
		},
		ExecutionFingerprint: strings.Repeat("b", 64), FingerprintScheme: wire.ScanFingerprintScheme,
		Required: true, CreatedAt: time.Now().UTC(),
	}
	testutil.FailErr(t, "CommitPromotion", workerStore.CommitPromotion(t.Context(), jobID, token, worker.PromotionCommit{Plan: plan}))
	store := scan.NewSQLStore(sqlDB)
	testutil.FailErr(t, "PublishPending", scantest.Coordinator(t, store, staticHeadSHA{sha: "closeout-head"}).PublishPending(t.Context(), plan.ScanID))
	rec, err := store.Reads.Get(t.Context(), plan.ScanID)
	testutil.FailErr(t, "Get scan", err)
	if rec == nil {
		t.Fatal("scan obligation missing")
	}
	return store, *rec
}

func completeSecurityLanding(t *testing.T, store *scan.SQLStore, evidenceStore inspector.EvidenceStore, projectDir string, rec wire.CodeScan) {
	t.Helper()
	result := &scanoutput.Result{}
	claimed, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim scan", err)
	if claimed.ID != rec.ID {
		t.Fatalf("claimed scan %q want %q", claimed.ID, rec.ID)
	}
	won, err := store.Runs.MarkComplete(t.Context(), claimed, result)
	testutil.FailErr(t, "MarkComplete", err)
	if !won {
		t.Fatalf("scan %s was not open for completion", rec.ID)
	}
	completed, err := store.Reads.Get(t.Context(), rec.ID)
	testutil.FailErr(t, "get completed scan", err)
	ins := inspector.NewSimpleInspector(evidenceStore)
	ins.ProjectDir = func(context.Context, string) (string, error) { return projectDir, nil }
	ing := &scan.IngesterImpl{
		Inspector: ins, Module: scancfg.DefaultModuleConfig(),
		Budget: scancfg.NewFindingBudget(scancfg.DefaultAgentBudget()), BlockOn: []string{"error"},
	}
	evidenceRec, err := ing.Ingest(t.Context(), scan.ScanSourceRegistry, result, scan.IngestMeta{
		ScanID: rec.ID, ProjectDir: projectDir, HeadSHA: rec.HeadSHA,
		SourceSnapshotID: rec.SourceSnapshotID, DelegationID: rec.DelegationID,
		AssessmentID: completed.AssessmentID, CoverageStatus: completed.CoverageStatus,
		ExecutionManifest: completed.ExecutionManifest, ExecutionFingerprint: completed.ExecutionFingerprint,
		TaskID: wire.ScanTaskID(rec.ID), Scanner: securityScannerContract(rec.ScannerID), Categories: rec.Categories,
	})
	testutil.FailErr(t, "Ingest", err)
	testutil.FailErr(t, "SaveIngest", store.Findings.SaveIngest(t.Context(), rec.ID, evidenceRec))
}

func securityScannerContract(id string) scancatalog.ScannerContract {
	return scancatalog.ScannerContract{
		ScannerID: id, Engine: "security-test", Driver: "security-test",
		Scope:                 scancatalog.ScopeSourceDriver,
		DefinitionFingerprint: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
}

// TestdataDir returns the shared test/testdata directory in the repository.
func TestdataDir(t *testing.T) string {
	t.Helper()
	file := testpath.CallerFile()
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "testdata"))
}

// ScanFixtureDir copies the bundled scan fixture into an isolated temporary
// Git repository so project attachment indexes only the fixture files rather
// than the enclosing source checkout.
func ScanFixtureDir(t *testing.T) string {
	t.Helper()
	src := filepath.Join(TestdataDir(t), "scan")
	dst := t.TempDir()
	err := filepath.Walk(src, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if rel == ".git" || strings.HasPrefix(rel, ".git"+string(filepath.Separator)) {
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		data, err := os.ReadFile(path) // #nosec G304 -- reading checked-in test fixture
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode())
	})
	testutil.FailErr(t, "copy scan fixture to isolated repo", err)
	gittest.InitCommit(t, dst, "scan fixture")
	return dst
}

func SecurityToolContext(sessionID, dir, agent string) tools.ToolContext {
	roots := []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID,
			Agent: agent},
		Source: tools.InvocationSource{Roots: roots,
			ActiveRootID: "r1"},
	}
}

// ProjectToolContext returns a ToolContext bound to the registered project and
// attached root for projectDir, creating the project if it is not yet attached.
func ProjectToolContext(t *testing.T, h *wiring.Harness, projectDir, sessionID, agent string) tools.ToolContext {
	t.Helper()
	wantCanon, err := scan.CanonicalPath(projectDir)
	testutil.FailErr(t, "canonical project dir", err)

	var (
		projectID string
		roots     []projectroot.RootRef
		activeID  string
	)
	if h.Server != nil && h.Server.Admin.Scan.Projects != nil {
		projects, err := h.Server.Admin.Scan.Projects.List(t.Context())
		testutil.FailErr(t, "list projects", err)
		for _, p := range projects {
			for _, r := range p.Roots {
				if r.ID == "" || r.Kind == "outside" {
					continue
				}
				canon, cErr := scan.CanonicalPath(r.Path)
				if cErr == nil && canon == wantCanon {
					projectID = p.ID
					activeID = r.ID
					for _, pr := range p.Roots {
						if pr.ID == "" || pr.Kind == "outside" {
							continue
						}
						roots = append(roots, projectroot.RootRef{
							ID: pr.ID, Label: pr.Label, Path: pr.Path, IsPrimary: pr.IsPrimary,
						})
					}
					break
				}
			}
			if projectID != "" {
				break
			}
		}
	}
	if projectID == "" {
		proj := CreateProjectHTTP(t, h.Server, projectDir)
		projectID = proj.ID
		for _, r := range proj.Roots {
			if r.ID == "" || r.Kind == "outside" {
				continue
			}
			roots = append(roots, projectroot.RootRef{
				ID: r.ID, Label: r.Label, Path: r.Path, IsPrimary: r.IsPrimary,
			})
			if activeID == "" || r.IsPrimary {
				activeID = r.ID
			}
		}
	}
	if projectID == "" || activeID == "" {
		t.Fatalf("could not resolve registered project root for %s", projectDir)
	}
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{
			ProjectID: projectID,
			SessionID: sessionID,
			Agent:     agent,
		},
		Source: tools.InvocationSource{
			Roots:        roots,
			ActiveRootID: activeID,
		},
	}
}

// projectScan is a scan together with the project that addresses it.
type projectScan struct {
	ProjectID string
	wire.CodeScan
}

func ScanURL(projectID, scanID string) string {
	return "/v1/projects/" + projectID + "/scans/" + scanID
}

func EnqueueCodeScan(t *testing.T, srv *api.Server, projectDir string, categories []wire.ScanCategory) projectScan {
	t.Helper()
	project := CreateProjectHTTP(t, srv, projectDir)
	return projectScan{ProjectID: project.ID, CodeScan: EnqueueSingleScanner(t, srv, project.ID, categories)}
}

func EnqueueSingleScanner(t *testing.T, srv *api.Server, projectID string, categories []wire.ScanCategory) wire.CodeScan {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), BackgroundSettleBudget)
	defer cancel()
	testutil.FailErr(t, "settle project attachment", srv.WaitForBackground(ctx))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, AuthedRequest(t, http.MethodGet, "/v1/projects/"+projectID+"/security", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET security status = %d body=%s", w.Code, w.Body.String())
	}
	var overview wire.SecurityOverview
	testutil.FailErr(t, "decode security overview", json.Unmarshal(w.Body.Bytes(), &overview))
	var scannerIDs []string
	for _, scanner := range overview.Scanners {
		matches := true
		for _, category := range categories {
			if !slices.Contains(scanner.Categories, category) {
				matches = false
			}
		}
		if matches {
			scannerIDs = append(scannerIDs, scanner.ID)
		}
	}
	if len(scannerIDs) != 1 {
		t.Fatalf("scanner selection for %v = %v, want one scanner", categories, scannerIDs)
	}
	body, err := json.Marshal(wire.FullScanRequest{ScannerIDs: scannerIDs})
	testutil.FailErr(t, "marshal full scan request", err)
	req := AuthedRequest(t, http.MethodPost, "/v1/projects/"+projectID+"/scans", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("POST /v1/projects/%s/scans status = %d body=%s", projectID, w.Code, w.Body.String())
	}
	var created wire.FullScanResponse
	testutil.FailErr(t, "decode full scan response", json.Unmarshal(w.Body.Bytes(), &created))
	if len(created.Passes) != 1 || len(created.Passes[0].Members) != 1 {
		t.Fatalf("single-scanner response = %+v, want one pass of scanner %s", created, scannerIDs[0])
	}
	pass := created.Passes[0]
	if pass.Members[0].ScannerID != scannerIDs[0] {
		t.Fatalf("single-scanner pass member = %+v, want scanner %s", pass.Members[0], scannerIDs[0])
	}
	return waitFullPassMemberScan(t, srv, projectID, pass)
}

// waitFullPassMemberScan returns the scan the pass's only member starts. A
// cadence dispatch that already holds the scanner's claim defers the member to
// the cadence's next wake, so the accepted response may still show it waiting.
func waitFullPassMemberScan(t *testing.T, srv *api.Server, projectID string, pass wire.SecurityFullPass) wire.CodeScan {
	t.Helper()
	member := pass.Members[0]
	testutil.WaitFor(t, "the pass member's scan starts", func() bool {
		switch member.Phase {
		case wire.FullPassMemberStarted:
			if member.Scan == nil {
				t.Fatalf("pass %s member %s started without a scan", pass.AssessmentID, member.ScannerID)
			}
			return true
		case wire.FullPassMemberNotStarted:
			t.Fatalf("pass %s member %s left the pass before starting", pass.AssessmentID, member.ScannerID)
		case wire.FullPassMemberWaitingForScanner, wire.FullPassMemberWaitingForPass:
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, AuthedRequest(t, http.MethodGet, "/v1/projects/"+projectID+"/security", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET security status = %d body=%s", w.Code, w.Body.String())
		}
		var overview wire.SecurityOverview
		testutil.FailErr(t, "decode security overview", json.Unmarshal(w.Body.Bytes(), &overview))
		for _, candidate := range []*wire.SecurityFullPass{overview.Running, overview.LastFull} {
			if candidate != nil && candidate.AssessmentID == pass.AssessmentID && len(candidate.Members) == 1 {
				member = candidate.Members[0]
			}
		}
		return false
	})
	return *member.Scan
}

func WaitScanComplete(t *testing.T, srv *api.Server, projectID, scanID string) wire.CodeScan {
	t.Helper()
	var got wire.CodeScan
	testutil.WaitFor(t, "the scan completes", func() bool {
		getReq := AuthedRequest(t, http.MethodGet, ScanURL(projectID, scanID)+"?view=full", nil)
		getW := httptest.NewRecorder()
		srv.ServeHTTP(getW, getReq)
		if getW.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d", ScanURL(projectID, scanID), getW.Code)
		}
		if err := json.Unmarshal(getW.Body.Bytes(), &got); err != nil {
			testutil.FailErr(t, "unmarshal scan get", err)
		}
		switch got.Status {
		case wire.CodeScanStatusComplete, wire.CodeScanStatusFailed, wire.CodeScanStatusTimedOut,
			wire.CodeScanStatusCanceled, wire.CodeScanStatusSuperseded:
			return true
		default:
			return false
		}
	})
	return got
}

func WaitScanPackComplete(t *testing.T, h *wiring.Harness, projectDir string, categories []any, timeout time.Duration) scantoolapi.ScanPackToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	args := map[string]any{"completion": "summary", "timeout_ms": timeout.Milliseconds()}
	if len(categories) > 0 {
		args["categories"] = categories
	}
	raw, err := h.ToolRegistry.Run(ctx, "scan_pack", args, ProjectToolContext(t, h, projectDir, "", "coordinator"))
	testutil.FailErr(t, "wait for scan_pack completion", err)
	var result scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "decode scan_pack summary", json.Unmarshal([]byte(raw), &result))
	switch result.Status {
	case wire.CodeScanStatusComplete, wire.CodeScanStatusFailed, wire.CodeScanStatusTimedOut,
		wire.CodeScanStatusCanceled, wire.CodeScanStatusSuperseded:
		return result
	default:
		t.Fatalf("scan pack did not finish within %s: status=%s error=%s scans=%+v", timeout, result.Status, result.Error, result.PerScan)
		return result
	}
}

func GetCodeScan(t *testing.T, srv *api.Server, projectID, scanID string) wire.CodeScan {
	t.Helper()
	getReq := AuthedRequest(t, http.MethodGet, ScanURL(projectID, scanID)+"?view=full", nil)
	getW := httptest.NewRecorder()
	srv.ServeHTTP(getW, getReq)
	if getW.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d body=%s", ScanURL(projectID, scanID), getW.Code, getW.Body.String())
	}
	var got wire.CodeScan
	if err := json.Unmarshal(getW.Body.Bytes(), &got); err != nil {
		testutil.FailErr(t, "unmarshal scan get", err)
	}
	return got
}

func AssertScanPackPerEngine(t *testing.T, srv *api.Server, projectID string, payload scantoolapi.ScanPackToolResult, wantEngines map[string]EngineScanExpect) {
	t.Helper()
	if len(payload.ScanIDs) != len(wantEngines) {
		t.Fatalf("scan_ids count = %d, want %d (%v)", len(payload.ScanIDs), len(wantEngines), payload.ScanIDs)
	}
	seen := map[string]wire.CodeScan{}
	for _, id := range payload.ScanIDs {
		rec := GetCodeScan(t, srv, projectID, id)
		if rec.ScannerID == "" {
			t.Fatalf("scan %s missing scanner_id", id)
		}
		seen[rec.ScannerID] = rec
	}
	for scannerID, expect := range wantEngines {
		rec, ok := seen[scannerID]
		if !ok {
			t.Fatalf("missing scan row for engine %q (scan_ids=%v)", scannerID, payload.ScanIDs)
		}
		AssertScanFindings(t, rec, expect.WantFile, expect.MinFindings)
	}
}

type EngineScanExpect struct {
	MinFindings int
	WantFile    string
}

func AssertScanFindings(t *testing.T, got wire.CodeScan, wantFile string, minCount int) {
	t.Helper()
	if err := checkScanFindings(got, wantFile, minCount); err != nil {
		testutil.FailErr(t, "checkScanFindings failed", err)
	}
}

func checkScanFindings(got wire.CodeScan, wantFile string, minCount int) error {
	if got.Status == wire.CodeScanStatusFailed {
		return fmt.Errorf("scan failed: %s", got.Error)
	}
	if got.Status != wire.CodeScanStatusComplete {
		return fmt.Errorf("scan status = %q", got.Status)
	}
	if got.FindingsCount < minCount {
		return fmt.Errorf("findings_count = %d, want >= %d", got.FindingsCount, minCount)
	}
	if wantFile == "" {
		return nil
	}
	for _, f := range got.Findings {
		for _, loc := range f.Locations {
			if strings.Contains(loc.URI, wantFile) {
				return nil
			}
		}
	}
	return fmt.Errorf("no finding with file containing %q (findings_count=%d, rows=%d)", wantFile, got.FindingsCount, len(got.Findings))
}

// Empty catalogs isolate finding counts from bundled hints and suppressions.
func stageEmptyHintsAndSuppressions(t *testing.T) {
	t.Helper()
	configtest.Overlay(t, map[config.Rel]string{
		config.ScanHints:   "hints: {}\n",
		config.ScanIgnores: "version: 1\nfindings: []\n",
	})
}
