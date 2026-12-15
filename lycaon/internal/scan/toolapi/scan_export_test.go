package toolapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubScanExportCoord struct {
	scanbase.ScanCoordinator
	findings []api.SecurityFinding
}

func (s *stubScanExportCoord) Query(_ context.Context, req scanbase.QueryRequest) (*api.ScanQueryResponse, error) {
	return scanbase.QuerySecurityFindings(req.ScanID, s.findings, nil, req)
}

func TestScanFindingsExportJSONLZeroRowsExplicitPageAndCeiling(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-scan", ToolCallID: "scan-call-1"},
		Source:   tools.InvocationSource{Roots: []tools.SourceRoot{{ID: "r1", Path: t.TempDir()}}, ActiveRootID: "r1"},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchRoot,
			SessionScratchExportMetaDir: hostMetaRoot,
			ScratchExport:               svc,
			MaxToolSpillBytes:           64 << 20,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// 1. Zero findings produces an empty JSONL file.
	emptyCoord := &stubScanExportCoord{}
	ctxZero, handledZero := tools.WithSaveAsDispatch(context.Background(), "empty.jsonl")
	outZero, err := (ResultViews{}).runScanQuery(ctxZero, map[string]any{"scan_ids": []any{"scan-0"}}, tctx, emptyCoord, nil)
	testutil.FailErr(t, "zero findings scan export", err)
	if !handledZero() {
		t.Fatalf("expected scan.findings dedicated selector to mark save_as handled")
	}
	var envZero struct {
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal empty export envelope", json.Unmarshal([]byte(outZero), &envZero))
	if envZero.Saved.Format != scratchexport.FormatJSONL || envZero.Saved.Bytes != 0 || !envZero.Saved.Complete || envZero.Saved.Rows == nil || *envZero.Saved.Rows != 0 {
		t.Fatalf("unexpected zero-row JSONL receipt: %+v", envZero.Saved)
	}
	emptyBytes, err := os.ReadFile(filepath.Join(scratchRoot, "empty.jsonl"))
	testutil.FailErr(t, "read empty.jsonl", err)
	if len(emptyBytes) != 0 {
		t.Fatalf("empty.jsonl had %d bytes, want 0", len(emptyBytes))
	}

	// 2. Full export emits one newline-terminated JSON object per finding.
	findings := []api.SecurityFinding{
		{ID: "f1", RuleID: "rule-a", Path: "a.go", Line: 10, Level: api.FindingLevelHigh, Message: "msg-1"},
		{ID: "f2", RuleID: "rule-b", Path: "b.go", Line: 20, Level: api.FindingLevelMedium, Message: "msg-2"},
		{ID: "f3", RuleID: "rule-c", Path: "c.go", Line: 30, Level: api.FindingLevelLow, Message: "msg-3"},
	}
	coord := &stubScanExportCoord{findings: findings}
	tctx.Identity.ToolCallID = "scan-call-2"
	ctxAll, _ := tools.WithSaveAsDispatch(context.Background(), "all.jsonl")
	outAll, err := (ResultViews{}).runScanQuery(ctxAll, map[string]any{"scan_ids": []any{"scan-1"}}, tctx, coord, nil)
	testutil.FailErr(t, "all findings scan export", err)
	if strings.Contains(outAll, "msg-1") {
		t.Fatalf("inline receipt leaked finding body: %s", outAll)
	}
	allBytes, err := os.ReadFile(filepath.Join(scratchRoot, "all.jsonl"))
	testutil.FailErr(t, "read all.jsonl", err)
	lines := strings.Split(strings.TrimSuffix(string(allBytes), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("all.jsonl lines = %d, want 3", len(lines))
	}
	for i, line := range lines {
		var f api.SecurityFinding
		testutil.FailErr(t, "parse JSONL finding line", json.Unmarshal([]byte(line), &f))
		if f.ID != findings[i].ID {
			t.Fatalf("line %d ID = %q, want %q", i, f.ID, findings[i].ID)
		}
	}

	// 3. Explicit limit/offset exports only the requested page (no widening).
	tctx.Identity.ToolCallID = "scan-call-3"
	ctxPage, _ := tools.WithSaveAsDispatch(context.Background(), "page.jsonl")
	_, err = (ResultViews{}).runScanQuery(ctxPage, map[string]any{
		"scan_ids": []any{"scan-1"},
		"offset":   1,
		"limit":    1,
	}, tctx, coord, nil)
	testutil.FailErr(t, "explicit page scan export", err)
	pageBytes, err := os.ReadFile(filepath.Join(scratchRoot, "page.jsonl"))
	testutil.FailErr(t, "read page.jsonl", err)
	pageLines := strings.Split(strings.TrimSuffix(string(pageBytes), "\n"), "\n")
	if len(pageLines) != 1 {
		t.Fatalf("page.jsonl lines = %d, want 1", len(pageLines))
	}
	var gotFinding api.SecurityFinding
	testutil.FailErr(t, "parse page finding", json.Unmarshal([]byte(pageLines[0]), &gotFinding))
	if gotFinding.ID != "f2" {
		t.Fatalf("page finding ID = %q, want f2", gotFinding.ID)
	}

	// 4. Tight ceiling stops cleanly at a complete JSONL record boundary.
	firstRowBytes := len(lines[0]) + 1
	tightCtx := tctx
	tightCtx.Identity.ToolCallID = "scan-call-4"
	tightCtx.Host.MaxToolSpillBytes = firstRowBytes + 10 // fits row 1, cuts mid-row 2
	ctxCap, _ := tools.WithSaveAsDispatch(context.Background(), "capped.jsonl")
	outCap, err := (ResultViews{}).runScanQuery(ctxCap, map[string]any{"scan_ids": []any{"scan-1"}}, tightCtx, coord, nil)
	testutil.FailErr(t, "capped findings scan export", err)
	var envCap struct {
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal capped envelope", json.Unmarshal([]byte(outCap), &envCap))
	if envCap.Saved.Complete || !envCap.Saved.ExportTruncated || envCap.Saved.Rows == nil || *envCap.Saved.Rows != 1 {
		t.Fatalf("unexpected capped JSONL receipt: %+v", envCap.Saved)
	}
	capBytes, err := os.ReadFile(filepath.Join(scratchRoot, "capped.jsonl"))
	testutil.FailErr(t, "read capped.jsonl", err)
	if string(capBytes) != lines[0]+"\n" {
		t.Fatalf("capped.jsonl = %q, want single complete row", string(capBytes))
	}
}
