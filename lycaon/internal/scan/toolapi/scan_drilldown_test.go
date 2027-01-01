package toolapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func registerNativeScanTools(t *testing.T) (*tools.DefaultRegistry, scanbase.ScanCoordinator, *scanbase.SQLStore, string) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "scan-drilldown.db")

	projectDir := t.TempDir()
	store := scanbase.NewSQLStore(sqlDB)
	coord := newTestCoordinator(t, store, nil)
	reg := tools.NewDefaultRegistry()
	if err := scantoolapi.RegisterScanTools(reg, coord, scantoolapi.ResultViews{Reads: store.Reads, FullPasses: store.FullPasses}, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, scancadence.New(store, coord, &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}, nil, scancfg.DefaultGatesConfig(), nil), nil, nil, nil); err != nil {
		testutil.FailErr(t, "RegisterScanTools failed", err)
	}
	return reg, coord, store, projectDir
}

func TestNativeScanListReturnsProjectScans(t *testing.T) {
	reg, _, store, projectDir := registerNativeScanTools(t)
	if err := store.Runs.Insert(context.Background(), wire.CodeScan{
		ID:            "scan-sca-1",
		CanonicalPath: projectDir,
		ScannerID:     "lycaon-sca",
		Categories:    []wire.ScanCategory{wire.ScanCategorySCA},
		Status:        wire.CodeScanStatusComplete,
		FindingsCount: 3,
		CreatedAt:     time.Now().UTC(),
	}, nil, ""); err != nil {
		testutil.FailErr(t, "store.Insert failed", err)
	}

	out, err := reg.Run(context.Background(), "scan_list", map[string]any{"limit": 10}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "scan_list failed", err)

	var listed scantoolapi.ListScansResponse
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		testutil.FailErr(t, "decode scan_list", err)
	}
	if listed.Count != 1 || len(listed.Scans) != 1 || listed.Scans[0].ID != "scan-sca-1" {
		t.Fatalf("listed = %+v", listed)
	}
}

func TestNativeScanListOmitsGuidance(t *testing.T) {
	reg, _, store, projectDir := registerNativeScanTools(t)
	if err := store.Runs.Insert(context.Background(), wire.CodeScan{
		ID:            "scan-sca-guide",
		CanonicalPath: projectDir,
		ScannerID:     "lycaon-sca",
		Categories:    []wire.ScanCategory{wire.ScanCategorySCA},
		Status:        wire.CodeScanStatusComplete,
		FindingsCount: 1,
		CreatedAt:     time.Now().UTC(),
	}, nil, ""); err != nil {
		testutil.FailErr(t, "store.Insert failed", err)
	}
	if err := store.Findings.SaveIngest(context.Background(), "scan-sca-guide", evidence.Record{
		GateVerdict: string(evidence.GateVerdictPassed),
		Artifacts: map[string]any{
			"findings": []wire.SecurityFinding{},
			"guidance": []wire.ScanGuidanceSummary{{
				Code:    "SCAN_SQL_INJECTION",
				Message: "example guidance that must not bloat scan_list",
			}},
			"findings_count":  1,
			"findings_stored": 0,
		},
	}); err != nil {
		testutil.FailErr(t, "store.SaveIngest failed", err)
	}

	out, err := reg.Run(context.Background(), "scan_list", map[string]any{"limit": 10}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "scan_list failed", err)
	var listed scantoolapi.ListScansResponse
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		testutil.FailErr(t, "decode scan_list", err)
	}
	if listed.Count != 1 || len(listed.Scans[0].Guidance) != 0 {
		t.Fatalf("scan_list must omit guidance; got %+v", listed.Scans[0])
	}
}

func TestNativeScanListEmptyHint(t *testing.T) {
	reg, _, _, projectDir := registerNativeScanTools(t)

	out, err := reg.Run(context.Background(), "scan_list", nil, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "scan_list failed", err)

	var listed scantoolapi.ListScansResponse
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		testutil.FailErr(t, "decode scan_list", err)
	}
	if listed.Count != 0 || listed.HintCode != "SCAN_LIST_EMPTY" || listed.Hint == "" {
		t.Fatalf("empty list = %+v", listed)
	}
}

func TestNativeScanSummaryAndErrors(t *testing.T) {
	reg, _, store, projectDir := registerNativeScanTools(t)
	if err := store.Runs.Insert(context.Background(), wire.CodeScan{
		ID:            "scan-sca-1",
		CanonicalPath: projectDir,
		ScannerID:     "lycaon-sca",
		Categories:    []wire.ScanCategory{wire.ScanCategorySCA},
		Status:        wire.CodeScanStatusComplete,
		FindingsCount: 3,
		CreatedAt:     time.Now().UTC(),
	}, nil, ""); err != nil {
		testutil.FailErr(t, "store.Insert failed", err)
	}
	tctx := scanToolContext("sess-1", projectDir)

	out, err := reg.Run(context.Background(), "scan_summary", map[string]any{"scan_ids": []any{"scan-sca-1"}}, tctx)
	testutil.FailErr(t, "scan_summary failed", err)
	var rec wire.CodeScan
	if err := json.Unmarshal([]byte(out), &rec); err != nil {
		testutil.FailErr(t, "decode summary", err)
	}
	if rec.ID != "scan-sca-1" {
		t.Fatalf("summary id = %q", rec.ID)
	}

	_, err = reg.Run(context.Background(), "scan_summary", map[string]any{"scan_ids": []any{"missing-scan"}}, tctx)
	if err == nil {
		t.Fatal("expected error for missing scan")
	}
	body := err.Error()
	if body == "" || strings.Contains(body, "sql:") {
		t.Fatalf("missing scan error = %q want structured reject without sql leak", body)
	}
	if !strings.Contains(body, policycode.ScanNotFound.String()) {
		t.Fatalf("missing scan error = %q want %s", body, policycode.ScanNotFound)
	}

	_, err = reg.Run(context.Background(), "scan_query", map[string]any{"scan_ids": []any{"missing-scan"}}, tctx)
	if err == nil {
		t.Fatal("expected error for missing scan query")
	}
	if body := err.Error(); strings.Contains(body, "sql:") {
		t.Fatalf("missing scan query error leaked sql: %q", body)
	}
	if !strings.Contains(err.Error(), policycode.ScanNotFound.String()) {
		t.Fatalf("missing scan query error = %q want %s", err.Error(), policycode.ScanNotFound)
	}

	_, err = reg.Run(context.Background(), "scan_summary", map[string]any{
		"scan_ids": []any{"scan-sca-1"},
		"view":     "invalid_view",
	}, tctx)
	if err == nil || !strings.Contains(err.Error(), "invalid view") {
		t.Fatalf("invalid view result = %v", err)
	}
}

func TestNativeScanSummaryRequiresOneSelector(t *testing.T) {
	reg, _, _, projectDir := registerNativeScanTools(t)
	tctx := scanToolContext("sess-1", projectDir)

	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{name: "missing", want: "scan_ids or pass_id is required"},
		{name: "blank pass", args: map[string]any{"pass_id": " "}, want: "scan_ids or pass_id is required"},
		{name: "both selectors", args: map[string]any{"scan_ids": []any{"scan-1"}, "pass_id": "pass-1"}, want: "give scan_ids or pass_id, not both"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := reg.Run(t.Context(), "scan_summary", tc.args, tctx)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("invalid selector = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestNativeScanQueryRequiresScanIDs(t *testing.T) {
	reg, _, _, projectDir := registerNativeScanTools(t)
	tctx := scanToolContext("sess-1", projectDir)

	_, err := reg.Run(context.Background(), "scan_query", nil, tctx)
	if err == nil || !strings.Contains(err.Error(), "scan_ids is required") {
		t.Fatalf("missing scan_ids = %v, want required error", err)
	}
}

func TestWorkflowDigestFeedsOnlyQueryableScansToTheRegisteredTool(t *testing.T) {
	reg, _, store, projectDir := registerNativeScanTools(t)
	testdbseed.InsertWorkflowRun(t, store.DB(), "run", "sess-1", testdbseed.DefaultProjectID)
	for _, status := range []wire.CodeScanStatus{wire.CodeScanStatusComplete, wire.CodeScanStatusFailed, wire.CodeScanStatusPending} {
		testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), wire.CodeScan{
			ID: "scan-" + string(status), WorkflowRunID: "run", CanonicalPath: projectDir,
			ScannerID: "lycaon-sca", Categories: []wire.ScanCategory{wire.ScanCategorySCA}, Status: status,
		}, nil, ""))
	}
	lines, err := scanbase.WorkflowWorkerScanDigest(t.Context(), store.Reads, "run")
	testutil.FailErr(t, "read workflow digest", err)
	var digest struct {
		IDs   []any `json:"scan_ids"`
		Bound []any `json:"bound_scan_ids"`
	}
	testutil.FailErr(t, "decode workflow digest", json.Unmarshal([]byte(strings.Join(lines, "\n")), &digest))
	if len(digest.Bound) != 3 {
		t.Fatalf("expected every bound scan in the digest, got %v", digest.Bound)
	}
	out, err := reg.Run(t.Context(), "scan_query", map[string]any{"scan_ids": digest.IDs}, scanToolContext("sess-1", projectDir))
	testutil.FailErr(t, "query the reported scans", err)
	var resp wire.ScanQueryResponse
	testutil.FailErr(t, "decode scan_query", json.Unmarshal([]byte(out), &resp))
	if resp.ScanID != "scan-"+string(wire.CodeScanStatusComplete) {
		t.Fatalf("scan_id = %q", resp.ScanID)
	}
}

func TestNativeScanListRequiresProjectRoot(t *testing.T) {
	reg, _, _, _ := registerNativeScanTools(t)
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
	}

	_, err := reg.Run(context.Background(), "scan_list", nil, tctx)
	if err == nil || !strings.Contains(err.Error(), "no project_dir") {
		t.Fatalf("missing project root = %v", err)
	}
}

func TestNativeScanSummaryPackAndPassID(t *testing.T) {
	reg, _, store, projectDir := registerNativeScanTools(t)
	for _, id := range []string{"scan-a", "scan-b"} {
		if err := store.Runs.Insert(t.Context(), wire.CodeScan{
			ID:            id,
			CanonicalPath: projectDir,
			ScannerID:     "lycaon-sca",
			Categories:    []wire.ScanCategory{wire.ScanCategorySCA},
			Status:        wire.CodeScanStatusComplete,
			CreatedAt:     time.Now().UTC(),
		}, nil, ""); err != nil {
			testutil.FailErr(t, "store.Insert failed", err)
		}
	}
	tctx := scanToolContext("sess-1", projectDir)
	tctx.Effects.Out = &tools.ToolInvocationOut{}

	out, err := reg.Run(t.Context(), "scan_summary", map[string]any{
		"scan_ids": []any{"scan-a", "scan-b"},
	}, tctx)
	testutil.FailErr(t, "scan_summary pack failed", err)
	var pack scantoolapi.ScanPackToolResult
	testutil.FailErr(t, "decode scan_summary pack", json.Unmarshal([]byte(out), &pack))
	if len(pack.ScanIDs) != 2 {
		t.Fatalf("pack scan_ids = %v", pack.ScanIDs)
	}

	_, err = reg.Run(t.Context(), "scan_summary", map[string]any{
		"pass_id": "missing-pass",
	}, tctx)
	if err == nil || !strings.Contains(err.Error(), policycode.ScanPassNotFound.String()) {
		t.Fatalf("missing pass_id = %v, want %s", err, policycode.ScanPassNotFound)
	}

	if _, err := (scantoolapi.ResultViews{}).SummarizeFullPass(t.Context(), "p1", "", nil); err == nil {
		t.Fatal("expected unconfigured error from empty ResultViews")
	}
}

// TestScanToolsRefuseMissingOrIncompleteScansWithTypedCodes runs scan_query,
// scan_compare and scan_pack against one complete and one pending scan and
// checks the code each refusal carries.
func TestScanToolsRefuseMissingOrIncompleteScansWithTypedCodes(t *testing.T) {
	reg, _, store, projectDir := registerNativeScanTools(t)
	const complete, pending = "11111111-aaaa-4aaa-8aaa-000000000001", "22222222-bbbb-4bbb-8bbb-000000000002"
	canonical, err := scanbase.CanonicalPath(projectDir)
	testutil.FailErr(t, "canonical project path", err)
	for id, status := range map[string]wire.CodeScanStatus{complete: wire.CodeScanStatusComplete, pending: wire.CodeScanStatusPending} {
		testutil.FailErr(t, "insert scan", store.Runs.Insert(context.Background(), wire.CodeScan{
			ID: id, CanonicalPath: canonical, ScannerID: "lycaon-sca",
			Categories: []wire.ScanCategory{wire.ScanCategorySCA}, Status: status, CreatedAt: time.Now().UTC(),
		}, nil, ""))
	}
	const missing = "33333333-cccc-4ccc-8ccc-000000000003"
	for _, tc := range []struct {
		tool string
		args map[string]any
		want policycode.Code
	}{
		{"scan_query", map[string]any{"scan_ids": []any{missing}, "view": "coverage"}, policycode.ScanNotFound},
		{"scan_query", map[string]any{"scan_ids": []any{pending}, "view": "coverage"}, policycode.ScanNotComplete},
		{"scan_query", map[string]any{"scan_ids": []any{missing}, "view": "groups"}, policycode.ScanNotFound},
		{"scan_query", map[string]any{"scan_ids": []any{complete, missing}}, policycode.ScanNotFound},
		{"scan_query", map[string]any{"scan_ids": []any{complete, pending}}, policycode.ScanNotComplete},
		{"scan_compare", map[string]any{"new_scan_id": missing}, policycode.ScanCompareNewNotFound},
		{"scan_compare", map[string]any{"new_scan_id": complete, "old_scan_id": missing}, policycode.ScanCompareOldNotFound},
		{"scan_pack", map[string]any{"categories": []any{"not-a-category"}}, policycode.ScanPackCategoryInvalid},
	} {
		_, err := reg.Run(context.Background(), tc.tool, tc.args, scanToolContext("sess-1", projectDir))
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != tc.want {
			t.Fatalf("%s %v: err = %v want %s", tc.tool, tc.args, err, tc.want)
		}
	}
}

func TestScanListMarksTruncatedWhenMoreScansExist(t *testing.T) {
	reg, _, store, projectDir := registerNativeScanTools(t)
	canonical, err := scanbase.CanonicalPath(projectDir)
	testutil.FailErr(t, "canonical", err)
	base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for i := range 101 {
		id := fmt.Sprintf("scan-%03d", i)
		testutil.FailErr(t, "insert "+id, store.Runs.Insert(t.Context(), wire.CodeScan{
			ID: id, CanonicalPath: canonical, ScannerID: "lycaon-sca",
			Categories: []wire.ScanCategory{wire.ScanCategorySCA},
			Status:     wire.CodeScanStatusComplete, CreatedAt: base.Add(time.Duration(i) * time.Minute),
		}, nil, ""))
	}
	tctx := scanToolContext("sess-1", projectDir)
	for _, limit := range []int{2, 100} {
		out, err := reg.Run(t.Context(), "scan_list", map[string]any{"limit": limit}, tctx)
		testutil.FailErr(t, "list scans", err)
		var resp scantoolapi.ListScansResponse
		testutil.FailErr(t, "decode list", json.Unmarshal([]byte(out), &resp))
		if resp.Count != limit || len(resp.Scans) != limit || !resp.Truncated ||
			resp.Scans[0].ID != "scan-100" || resp.Scans[limit-1].ID != fmt.Sprintf("scan-%03d", 101-limit) {
			t.Fatalf("limit=%d list = %+v", limit, resp)
		}
	}
}

func TestScanSummaryCardUsesStoredFindingsCount(t *testing.T) {
	reg, _, store, projectDir := registerNativeScanTools(t)
	canonical, err := scanbase.CanonicalPath(projectDir)
	testutil.FailErr(t, "canonical", err)
	testutil.FailErr(t, "insert", store.Runs.Insert(t.Context(), wire.CodeScan{
		ID: "scan-expanded", CanonicalPath: canonical, ScannerID: "lycaon-sast",
		Categories: []wire.ScanCategory{wire.ScanCategorySAST},
		Status:     wire.CodeScanStatusPending, CreatedAt: time.Now().UTC(),
	}, nil, ""))
	claimed, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim", err)
	findings := []wire.SecurityFinding{
		{RuleID: "r1", Level: wire.FindingLevelHigh, Fingerprints: wire.SecurityFindingFingerprints{Primary: "fp-1"}, Message: "a", Locations: []wire.SecurityFindingLocation{{URI: "a.go", StartLine: 1}}},
		{RuleID: "r2", Level: wire.FindingLevelHigh, Fingerprints: wire.SecurityFindingFingerprints{Primary: "fp-2"}, Message: "b", Locations: []wire.SecurityFindingLocation{{URI: "b.go", StartLine: 2}}},
	}
	won, err := store.Runs.FinalizeCompleteJSON(t.Context(), claimed, []byte(`{"FindingsCount":1}`), findings, nil, wire.ScanCoverageComplete)
	testutil.FailErr(t, "finalize", err)
	if !won {
		t.Fatal("expected completion win")
	}

	tctx := scanToolContext("sess-1", projectDir)
	tctx.Effects.Out = &tools.ToolInvocationOut{}
	_, err = reg.Run(t.Context(), "scan_summary", map[string]any{"scan_ids": []any{"scan-expanded"}}, tctx)
	testutil.FailErr(t, "scan_summary", err)
	if len(tctx.Effects.Out.CardFacts) != 1 {
		t.Fatalf("card facts = %+v, want 1", tctx.Effects.Out.CardFacts)
	}
	fact := tctx.Effects.Out.CardFacts[0]
	if fact.Count != 2 || fact.High != 2 {
		t.Fatalf("card fact = count:%d high:%d, want 2/2", fact.Count, fact.High)
	}
}

func TestScanPackQueryReturnsFixedFindingsSince(t *testing.T) {
	reg, _, store, projectDir := registerNativeScanTools(t)
	canonical, err := scanbase.CanonicalPath(projectDir)
	testutil.FailErr(t, "canonical", err)
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	runScan := func(id, scanner, snapID string, at time.Time, findings []wire.SecurityFinding) {
		t.Helper()
		testutil.FailErr(t, "insert "+id, store.Runs.Insert(t.Context(), wire.CodeScan{
			ID: id, CanonicalPath: canonical, ScannerID: scanner,
			Categories: []wire.ScanCategory{wire.ScanCategorySAST},
			Status:     wire.CodeScanStatusPending, CreatedAt: at,
			SourceSnapshotID: snapID,
		}, nil, ""))
		claimed, err := store.Runs.ClaimNext(t.Context())
		testutil.FailErr(t, "claim "+id, err)
		won, err := store.Runs.FinalizeCompleteJSON(t.Context(), claimed, []byte(`{}`), findings, nil, wire.ScanCoverageComplete)
		testutil.FailErr(t, "finalize "+id, err)
		if !won {
			t.Fatalf("finalize %s lost", id)
		}
	}

	fixedFinding := wire.SecurityFinding{
		RuleID: "r1", Level: wire.FindingLevelHigh, Fingerprints: wire.SecurityFindingFingerprints{Primary: "fp-fixed"}, Message: "fixed issue",
		Locations: []wire.SecurityFindingLocation{{URI: "a.go", StartLine: 5}},
	}
	runScan("scan-sast-1", "lycaon-sast", "snap-before", t0, []wire.SecurityFinding{fixedFinding})
	runScan("scan-sast-2", "lycaon-sast", "snap-after", t0.Add(time.Minute), nil)
	runScan("scan-sca-1", "lycaon-sca", "snap-after", t0.Add(2*time.Minute), nil)
	sast2, err := store.Reads.Get(t.Context(), "scan-sast-2")
	testutil.FailErr(t, "get scan-sast-2", err)
	testutil.FailErr(t, "record fixed event", store.Findings.RecordFindingHistory(t.Context(), sast2, scanbase.FindingHistory{Fixed: []wire.SecurityFinding{fixedFinding}}, t0.Add(time.Minute)))

	tctx := scanToolContext("sess-1", projectDir)
	out, err := reg.Run(t.Context(), "scan_query", map[string]any{
		"scan_ids":    []any{"scan-sast-2", "scan-sca-1"},
		"fixed_since": t0.Add(-time.Minute).Format(time.RFC3339),
	}, tctx)
	testutil.FailErr(t, "scan_query pack fixed_since", err)
	var resp scantoolapi.ScanPackQueryResponse
	testutil.FailErr(t, "decode pack query", json.Unmarshal([]byte(out), &resp))
	if len(resp.FixedFindings) != 1 || resp.FixedFindings[0].Fingerprints.Primary != "fp-fixed" {
		t.Fatalf("pack fixed_findings = %+v, want [fp-fixed]", resp.FixedFindings)
	}
}
