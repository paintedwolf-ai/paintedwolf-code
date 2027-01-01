package hostcontracts

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func seedLedgerExportServer(t *testing.T) (*hostapi.Server, wire.Project, *scan.SQLStore, string) {
	t.Helper()
	dir := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o600))

	store := scan.NewSQLStore(testdbfixture.Open(t, "ledger-export.db"))
	coord := scantest.Coordinator(t, store, nil)
	registry := contractfixture.MultiScannerRegistry{}
	srv, _, _ := contractfixture.NewSettingsTestServer(t, func(d *hostapi.Dependencies) {
		gates := scancfg.DefaultGatesConfig()
		cadence := scancadence.New(store, coord, registry, d.Core.Settings.SecurityScanners, gates, &scan.TriggerService{
			Coordinator: coord, Registry: registry, Gates: gates, Settings: d.Core.Settings.SecurityScanners,
		})
		surfaceGate := &settings.ProjectSurfaceGate{
			Surface: projectcontrib.SurfaceScanConfig, Surfaces: d.Core.Settings.TrustSurfaces, Projects: d.Core.Projects,
		}
		cadence.Ignores.OverlayRootsApply = surfaceGate.FilterPaths
		d.Scans.ScanCoordinator = coord
		d.Scans.ScannerRegistry = registry
		d.Scans.ScanCadence = cadence
	})

	var proj wire.Project
	contractfixture.DecodeCreateProjectForTest(t, srv, dir, &proj)
	contractfixture.DrainBackground(t, srv)
	canonicalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		canonicalDir = dir
	}
	testdbseed.InsertProjectRoot(t, store.DB(), proj.ID, canonicalDir)
	return srv, proj, store, canonicalDir
}

func seedCompletedLedgerScan(
	t *testing.T,
	store *scan.SQLStore,
	id, root, scanner string,
	category wire.ScanCategory,
	at time.Time,
	findings []wire.SecurityFinding,
) {
	t.Helper()
	testutil.FailErr(t, "upsert series "+scanner, store.Series.UpsertSeries(t.Context(), scan.SeriesRow{
		CanonicalPath:                   root,
		ScannerID:                       scanner,
		Categories:                      []wire.ScanCategory{category},
		LastCompletedAt:                 at,
		LastCoveredExecutionFingerprint: "exec-" + scanner,
		UpdatedAt:                       at,
	}))
	job := wire.CodeScan{
		ID:            id,
		CanonicalPath: root,
		ScannerID:     scanner,
		TargetKind:    wire.ScanTargetFull,
		Status:        "pending",
		CreatedAt:     at,
	}
	testutil.FailErr(t, "insert "+id, store.Runs.Insert(t.Context(), job, nil, ""))
	claimed, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim "+id, err)
	won, err := store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{FindingsCount: len(findings), Findings: findings})
	testutil.FailErr(t, "complete "+id, err)
	if !won {
		t.Fatalf("scan %s lost completion claim", id)
	}
	completed, err := store.Reads.Get(t.Context(), claimed.ID)
	testutil.FailErr(t, "get "+id, err)
	testutil.FailErr(t, "record events "+id, store.Findings.RecordFindingHistory(t.Context(), completed, scan.FindingHistory{Introduced: findings}, at))
}

func extractSARIFRuleIDs(t *testing.T, body []byte) []string {
	t.Helper()
	var doc struct {
		Runs []struct {
			Results []struct {
				RuleID string `json:"ruleId"`
			} `json:"results"`
		} `json:"runs"`
	}
	testutil.FailErr(t, "decode sarif", json.Unmarshal(body, &doc))
	var ids []string
	for _, run := range doc.Runs {
		for _, res := range run.Results {
			ids = append(ids, res.RuleID)
		}
	}
	return ids
}

func extractOpenVEXVulnNames(t *testing.T, body []byte) []string {
	t.Helper()
	var doc struct {
		Statements []struct {
			Vulnerability struct {
				Name string `json:"name"`
			} `json:"vulnerability"`
		} `json:"statements"`
	}
	testutil.FailErr(t, "decode openvex", json.Unmarshal(body, &doc))
	names := make([]string, 0, len(doc.Statements))
	for _, stmt := range doc.Statements {
		names = append(names, stmt.Vulnerability.Name)
	}
	return names
}

func makeAdvisoryFinding(ruleID, cveID string, line int) wire.SecurityFinding {
	f := findingstest.Finding(ruleID, wire.FindingLevelHigh, "vulnerable dependency", "go.mod", line)
	f.Properties = &wire.SecurityFindingProperties{
		Lycaon: &wire.SecurityFindingLycaonProperties{
			Advisory: &wire.AdvisoryRef{
				CVEIDs: []string{cveID},
				Package: &wire.AdvisoryPackageRef{
					Name:      "example.com/pkg",
					Ecosystem: "go",
					Version:   "1.0.0",
				},
			},
		},
	}
	return f
}

func assertExactRuleSet(t *testing.T, got []string, want map[string]struct{}) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("exported count = %d, want %d", len(got), len(want))
	}
	seen := make(map[string]struct{}, len(got))
	for _, id := range got {
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate exported finding %q", id)
		}
		if _, ok := want[id]; !ok {
			t.Fatalf("unexpected exported finding %q", id)
		}
		seen[id] = struct{}{}
	}
}

func TestFindingExportPaginatesAcrossPageBoundaryAndPreservesFilterIdentities(t *testing.T) {
	srv, proj, store, root := seedLedgerExportServer(t)
	now := time.Now().UTC()

	want := make(map[string]struct{}, 501)
	highFindings := make([]wire.SecurityFinding, 500)
	for i := range highFindings {
		ruleID := fmt.Sprintf("rule-high-%04d", i)
		want[ruleID] = struct{}{}
		highFindings[i] = findingstest.Finding(ruleID, wire.FindingLevelHigh, "msg", "main.go", i+1)
	}
	lowFinding := findingstest.Finding("rule-low-excluded", wire.FindingLevelLow, "low", "main.go", 9999)
	seedCompletedLedgerScan(t, store, "scan-500-a", root, "sast-a", wire.ScanCategorySAST, now, append(highFindings, lowFinding))

	// 500-match control with filter: exact 500 high findings, low excluded.
	w500 := contractfixture.LedgerRequest(t, srv, http.MethodPost,
		"/v1/projects/"+proj.ID+"/findings/export",
		`{"format":"sarif","query":{"levels":["high"]}}`)
	if w500.Code != http.StatusOK {
		t.Fatalf("500 export status = %d body=%s", w500.Code, w500.Body.String())
	}
	if !strings.Contains(w500.Header().Get("Content-Disposition"), "attachment") {
		t.Fatalf("500 export missing attachment Content-Disposition: %q", w500.Header().Get("Content-Disposition"))
	}
	assertExactRuleSet(t, extractSARIFRuleIDs(t, w500.Body.Bytes()), want)

	// 501-match transition across a second scanner: all 501 identities exported without duplicates or omissions.
	tailRule := "rule-high-0500-tail"
	want[tailRule] = struct{}{}
	extraHigh := findingstest.Finding(tailRule, wire.FindingLevelHigh, "tail", "main.go", 501)
	seedCompletedLedgerScan(t, store, "scan-501-b", root, "sast-b", wire.ScanCategorySAST, now.Add(time.Second), []wire.SecurityFinding{extraHigh})

	w501 := contractfixture.LedgerRequest(t, srv, http.MethodPost,
		"/v1/projects/"+proj.ID+"/findings/export",
		`{"format":"sarif","query":{"levels":["high"]}}`)
	if w501.Code != http.StatusOK {
		t.Fatalf("501 export status = %d body=%s", w501.Code, w501.Body.String())
	}
	assertExactRuleSet(t, extractSARIFRuleIDs(t, w501.Body.Bytes()), want)

	// OpenVEX over the same 501+1 dataset with 1 advisory: paginates all inputs and intentionally emits only the advisory.
	advisory := makeAdvisoryFinding("rule-sca-advisory", "CVE-2026-4242", 1)
	seedCompletedLedgerScan(t, store, "scan-sca-c", root, "sca-c", wire.ScanCategorySCA, now.Add(2*time.Second), []wire.SecurityFinding{advisory})

	wVex := contractfixture.LedgerRequest(t, srv, http.MethodPost,
		"/v1/projects/"+proj.ID+"/findings/export",
		`{"format":"openvex","query":{"levels":["high"]}}`)
	if wVex.Code != http.StatusOK {
		t.Fatalf("openvex export status = %d body=%s", wVex.Code, wVex.Body.String())
	}
	gotVulns := extractOpenVEXVulnNames(t, wVex.Body.Bytes())
	if len(gotVulns) != 1 || gotVulns[0] != "CVE-2026-4242" {
		t.Fatalf("openvex statements = %v, want [CVE-2026-4242]", gotVulns)
	}
}

func TestFindingExportEnforcesCeilingBeforeFormatFilteringWithoutPartialAttachment(t *testing.T) {
	srv, proj, store, root := seedLedgerExportServer(t)
	now := time.Now().UTC()

	want := make(map[string]struct{}, 5000)
	batch := make([]wire.SecurityFinding, 4999)
	for i := range batch {
		ruleID := fmt.Sprintf("rule-ceiling-%05d", i)
		want[ruleID] = struct{}{}
		batch[i] = findingstest.Finding(ruleID, wire.FindingLevelHigh, "msg", "main.go", i+1)
	}
	advisory := makeAdvisoryFinding("rule-ceiling-advisory", "CVE-2026-9999", 1)
	want[advisory.RuleID] = struct{}{}
	seedCompletedLedgerScan(t, store, "scan-ceiling-sast", root, "sast-a", wire.ScanCategorySAST, now, batch)
	seedCompletedLedgerScan(t, store, "scan-ceiling-sca", root, "sca-a", wire.ScanCategorySCA, now.Add(time.Second), []wire.SecurityFinding{advisory})

	// At ceiling (5000 matches): SARIF succeeds with all 5000 exact identities.
	w5000 := contractfixture.LedgerRequest(t, srv, http.MethodPost,
		"/v1/projects/"+proj.ID+"/findings/export",
		`{"format":"sarif","query":{"levels":["high"]}}`)
	if w5000.Code != http.StatusOK {
		t.Fatalf("5000 export status = %d body=%s", w5000.Code, w5000.Body.String())
	}
	assertExactRuleSet(t, extractSARIFRuleIDs(t, w5000.Body.Bytes()), want)

	// At ceiling (5000 matches): OpenVEX succeeds and emits only the 1 advisory statement.
	wVex5000 := contractfixture.LedgerRequest(t, srv, http.MethodPost,
		"/v1/projects/"+proj.ID+"/findings/export",
		`{"format":"openvex","query":{"levels":["high"]}}`)
	if wVex5000.Code != http.StatusOK {
		t.Fatalf("5000 openvex export status = %d body=%s", wVex5000.Code, wVex5000.Body.String())
	}
	gotVulns := extractOpenVEXVulnNames(t, wVex5000.Body.Bytes())
	if len(gotVulns) != 1 || gotVulns[0] != "CVE-2026-9999" {
		t.Fatalf("5000 openvex statements = %v, want [CVE-2026-9999]", gotVulns)
	}

	// Cross ceiling (5001 matches): BOTH SARIF and OpenVEX fail explicitly before writing any attachment.
	overflow := findingstest.Finding("rule-ceiling-overflow", wire.FindingLevelHigh, "overflow", "main.go", 5001)
	seedCompletedLedgerScan(t, store, "scan-ceiling-overflow", root, "sast-b", wire.ScanCategorySAST, now.Add(2*time.Second), []wire.SecurityFinding{overflow})

	for _, format := range []string{"sarif", "openvex"} {
		w := contractfixture.LedgerRequest(t, srv, http.MethodPost,
			"/v1/projects/"+proj.ID+"/findings/export",
			`{"format":"`+format+`","query":{"levels":["high"]}}`)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s 5001 status = %d, want 400 body=%s", format, w.Code, w.Body.String())
		}
		if disp := w.Header().Get("Content-Disposition"); disp != "" {
			t.Fatalf("%s 5001 error wrote Content-Disposition = %q, want empty", format, disp)
		}
		if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("%s 5001 error Content-Type = %q, want application/json", format, ct)
		}
		var errResp wire.ErrorResponse
		testutil.FailErr(t, "decode error", json.Unmarshal(w.Body.Bytes(), &errResp))
		if errResp.Code != wire.ApiErrorCodeInvalidRequest {
			t.Fatalf("%s 5001 code = %q, want invalid_request", format, errResp.Code)
		}
		if field, _ := errResp.Details["field"].(string); field != "query" {
			t.Fatalf("%s 5001 details.field = %q, want query", format, field)
		}
		if total, _ := errResp.Details["total_match"].(float64); int(total) != 5001 {
			t.Fatalf("%s 5001 details.total_match = %v, want 5001", format, errResp.Details["total_match"])
		}
		if limit, _ := errResp.Details["limit"].(float64); int(limit) != 5000 {
			t.Fatalf("%s 5001 details.limit = %v, want 5000", format, errResp.Details["limit"])
		}
		if reason, _ := errResp.Details["reason"].(string); reason == "" {
			t.Fatalf("%s 5001 details.reason is empty: %+v", format, errResp.Details)
		}
	}
}

func TestFindingExportPreservesRequestCancellationWithoutAttachment(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o600))

	store := scan.NewSQLStore(testdbfixture.Open(t, "ledger-export-cancel.db"))
	coord := scantest.Coordinator(t, store, nil)
	registry := contractfixture.MultiScannerRegistry{}
	ctx, cancel := context.WithCancel(t.Context())
	reachedExport := false
	srv, _, _ := contractfixture.NewSettingsTestServer(t, func(d *hostapi.Dependencies) {
		gates := scancfg.DefaultGatesConfig()
		cadence := scancadence.New(store, coord, registry, d.Core.Settings.SecurityScanners, gates, &scan.TriggerService{
			Coordinator: coord, Registry: registry, Gates: gates, Settings: d.Core.Settings.SecurityScanners,
		})
		surfaceGate := &settings.ProjectSurfaceGate{
			Surface: projectcontrib.SurfaceScanConfig, Surfaces: d.Core.Settings.TrustSurfaces, Projects: d.Core.Projects,
		}
		cadence.Ignores.OverlayRootsApply = func(callCtx context.Context, paths []string) []string {
			reachedExport = true
			cancel()
			return surfaceGate.FilterPaths(callCtx, paths)
		}
		d.Scans.ScanCoordinator = coord
		d.Scans.ScannerRegistry = registry
		d.Scans.ScanCadence = cadence
	})

	var proj wire.Project
	contractfixture.DecodeCreateProjectForTest(t, srv, dir, &proj)
	contractfixture.DrainBackground(t, srv)
	canonicalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		canonicalDir = dir
	}
	testdbseed.InsertProjectRoot(t, store.DB(), proj.ID, canonicalDir)

	req := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+proj.ID+"/findings/export",
		strings.NewReader(`{"format":"sarif"}`)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if !reachedExport {
		t.Fatal("cancellation did not occur during FindingLedgerExport")
	}
	if w.Code != httpio.StatusClientClosedRequest {
		t.Fatalf("canceled export status = %d, want %d body=%s", w.Code, httpio.StatusClientClosedRequest, w.Body.String())
	}
	if disp := w.Header().Get("Content-Disposition"); disp != "" {
		t.Fatalf("canceled export wrote Content-Disposition = %q, want empty", disp)
	}
	if w.Body.Len() != 0 {
		t.Fatalf("canceled export wrote %d bytes, want 0", w.Body.Len())
	}
}
