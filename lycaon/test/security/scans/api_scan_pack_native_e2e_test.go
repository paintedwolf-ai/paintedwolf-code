package scans

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/test/security"

	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func decodeNativeScanQueryResponse(raw, wantScanID string) (wire.ScanQueryResponse, error) {
	var resp wire.ScanQueryResponse
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		return resp, fmt.Errorf("decode query response: %w", err)
	}
	if resp.ScanID != wantScanID {
		return resp, fmt.Errorf("scan_id = %q, want %q", resp.ScanID, wantScanID)
	}
	if len(resp.Findings) == 0 {
		return resp, fmt.Errorf("expected non-empty findings for scan %q, got 0 (total_match=%d)", wantScanID, resp.TotalMatch)
	}
	for i, f := range resp.Findings {
		if f.RuleID == "" {
			return resp, fmt.Errorf("finding[%d] has empty rule_id", i)
		}
		if f.Tool.Name == "" {
			return resp, fmt.Errorf("finding[%d] (%s) has empty tool.name", i, f.RuleID)
		}
	}
	return resp, nil
}

func TestDecodeNativeScanQueryResponseControls(t *testing.T) {
	t.Parallel()
	valid := `{"scan_id":"scan-sast","findings":[{"rule_id":"sast.sql","tool":{"name":"opengrep"}}],"total_match":1,"guidance":[]}`
	got, err := decodeNativeScanQueryResponse(valid, "scan-sast")
	if err != nil {
		t.Fatalf("valid response rejected: %v", err)
	}
	if got.ScanID != "scan-sast" || len(got.Findings) != 1 || got.Findings[0].RuleID != "sast.sql" || got.Findings[0].Tool.Name != "opengrep" {
		t.Fatalf("decoded response = %+v, want scan-sast with sast.sql/opengrep", got)
	}

	omittedFindings := `{"scan_id":"scan-sast","total_match":0,"guidance":[]}`
	if _, err := decodeNativeScanQueryResponse(omittedFindings, "scan-sast"); err == nil {
		t.Fatal("omitted findings key unexpectedly accepted")
	}

	explicitEmpty := `{"scan_id":"scan-sast","findings":[],"total_match":0,"guidance":[]}`
	if _, err := decodeNativeScanQueryResponse(explicitEmpty, "scan-sast"); err == nil {
		t.Fatal("explicit empty findings slice unexpectedly accepted")
	}

	wrongScan := `{"scan_id":"scan-sca","findings":[{"rule_id":"sca.cve","tool":{"name":"osv-scanner"}}],"total_match":1,"guidance":[]}`
	if _, err := decodeNativeScanQueryResponse(wrongScan, "scan-sast"); err == nil {
		t.Fatal("wrong scan_id response unexpectedly accepted")
	}
}

func TestAPIScanPackNativeQueryE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("scan_pack + native query E2E skipped in -short")
	}

	projectDir := security.ScanFixtureDir(t)
	h := wiring.BuildForTest(t, wiring.WithBundledScanners())
	t.Setenv("LYCAON_TEST", "")
	skipIfOpenGrepUnavailable(t)
	h.Start(t)

	project := security.CreateProjectHTTP(t, h.Server, projectDir)
	payload := security.WaitScanPackComplete(t, h, projectDir, []any{"all"}, security.BundledScannerWaitBudget)
	if payload.Status != wire.CodeScanStatusComplete {
		t.Fatalf("scan_pack status = %q error=%q", payload.Status, payload.Error)
	}
	if len(payload.PerScan) < 3 {
		t.Fatalf("per_scan rows = %d, want 3", len(payload.PerScan))
	}
	if payload.FindingsCount < 1 {
		t.Fatalf("findings_count = %d, want >= 1", payload.FindingsCount)
	}

	var scaScanID string
	for _, row := range payload.PerScan {
		if row.ScannerID == "lycaon-sca" && row.FindingsCount > 0 {
			scaScanID = row.ScanID
			break
		}
	}
	if scaScanID == "" {
		t.Fatalf("no SCA row with findings in per_scan: %+v", payload.PerScan)
	}

	tctx := security.ProjectToolContextForProject(t, h, project.ID, projectDir, "", "coordinator")
	scaRaw, err := h.ToolRegistry.Run(context.Background(), "scan_query", map[string]any{
		"scan_ids": []any{scaScanID},
		"limit":    5,
	}, tctx)
	if err != nil {
		t.Fatalf("scan_query SCA: %v", err)
	}
	scaResp, err := decodeNativeScanQueryResponse(scaRaw, scaScanID)
	if err != nil {
		t.Fatalf("SCA query validation failed: %v body=%s", err, scaRaw)
	}

	var sastScanID string
	for _, row := range payload.PerScan {
		if row.ScannerID == "lycaon-sast" && row.FindingsCount > 0 {
			sastScanID = row.ScanID
			break
		}
	}
	if sastScanID == "" {
		t.Fatalf("no SAST row with findings in per_scan: %+v", payload.PerScan)
	}
	sastRaw, err := h.ToolRegistry.Run(context.Background(), "scan_query", map[string]any{
		"scan_ids": []any{sastScanID},
		"limit":    10,
	}, tctx)
	if err != nil {
		t.Fatalf("scan_query SAST: %v", err)
	}
	sastResp, err := decodeNativeScanQueryResponse(sastRaw, sastScanID)
	if err != nil {
		t.Fatalf("SAST query validation failed: %v body=%s", err, sastRaw)
	}
	if scaResp.Findings[0].Tool.Name == sastResp.Findings[0].Tool.Name {
		t.Fatalf("SCA and SAST findings reported identical tool %q; expected distinct engine provenance", scaResp.Findings[0].Tool.Name)
	}

	// Empty-match control: querying a non-matching rule returns zero findings on
	// a fresh response for the requested scan rather than leaking prior results.
	emptyRaw, err := h.ToolRegistry.Run(context.Background(), "scan_query", map[string]any{
		"scan_ids": []any{sastScanID},
		"rule_id":  "nonexistent-rule-id-control",
		"limit":    5,
	}, tctx)
	if err != nil {
		t.Fatalf("scan_query empty control: %v", err)
	}
	var emptyResp wire.ScanQueryResponse
	if err := json.Unmarshal([]byte(emptyRaw), &emptyResp); err != nil {
		t.Fatalf("decode empty control response: %v body=%s", err, emptyRaw)
	}
	if emptyResp.ScanID != sastScanID || len(emptyResp.Findings) != 0 || emptyResp.TotalMatch != 0 {
		t.Fatalf("empty control = (scan=%q findings=%d total=%d), want (%q, 0, 0)",
			emptyResp.ScanID, len(emptyResp.Findings), emptyResp.TotalMatch, sastScanID)
	}

	// Wrong-scan control: querying a nonexistent scan ID fails closed.
	if _, err := h.ToolRegistry.Run(context.Background(), "scan_query", map[string]any{
		"scan_ids": []any{"nonexistent-scan-id-control"},
		"limit":    5,
	}, tctx); err == nil {
		t.Fatal("scan_query for nonexistent scan_id unexpectedly succeeded")
	}
}
