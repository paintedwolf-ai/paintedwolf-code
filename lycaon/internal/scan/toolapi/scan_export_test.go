package toolapi

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubScanExportCoord struct {
	scanbase.ScanCoordinator
	findings      []api.SecurityFinding
	mutateOnQuery func()
	getCount      atomic.Int32
}

func (s *stubScanExportCoord) Get(_ context.Context, scanID string) (*api.CodeScan, error) {
	n := s.getCount.Add(1)
	findings := s.findings
	if s.mutateOnQuery != nil && n > 1 {
		s.mutateOnQuery()
		findings = s.findings
	}
	return &api.CodeScan{
		ID:            scanID,
		Status:        api.CodeScanStatusComplete,
		Findings:      findings,
		FindingsCount: len(findings),
	}, nil
}

func (s *stubScanExportCoord) Query(_ context.Context, req scanbase.QueryRequest) (*api.ScanQueryResponse, error) {
	return scanbase.QuerySecurityFindings(req.ScanID, s.findings, nil, req)
}

func TestScanFindingsExportJSONLOffsetZeroStabilityAndResumeFromFirstOmitted(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	tctx := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-scan-1"},
		Identity: tools.InvocationIdentity{
			SessionID:  "sess-scan",
			MessageID:  "msg-scan-1",
			ToolCallID: "scan-call-1",
		},
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: t.TempDir(), IsPrimary: true}}, ActiveRootID: "r1"},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchRoot,
			SessionScratchExportMetaDir: hostMetaRoot,
			ScratchExport:               svc,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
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

	// 2. Full export emits one newline-terminated JSON object per finding.
	findings := []api.SecurityFinding{
		{RuleID: "rule-a", Level: api.FindingLevelHigh, Message: "msg-1", Locations: []api.SecurityFindingLocation{{Path: "a.go", StartLine: 10}}},
		{RuleID: "rule-b", Level: api.FindingLevelMedium, Message: "msg-2", Locations: []api.SecurityFindingLocation{{Path: "b.go", StartLine: 20}}},
		{RuleID: "rule-c", Level: api.FindingLevelLow, Message: "msg-3", Locations: []api.SecurityFindingLocation{{Path: "c.go", StartLine: 30}}},
		{RuleID: "rule-d", Level: api.FindingLevelLow, Message: "msg-4", Locations: []api.SecurityFindingLocation{{Path: "d.go", StartLine: 40}}},
	}
	coord := &stubScanExportCoord{findings: findings}
	tctx.Invocation.ID = "inv-scan-2"
	ctxAll, _ := tools.WithSaveAsDispatch(context.Background(), "all.jsonl")
	outAll, err := (ResultViews{}).runScanQuery(ctxAll, map[string]any{"scan_ids": []any{"scan-1"}}, tctx, coord, nil)
	testutil.FailErr(t, "all findings scan export", err)
	if strings.Contains(outAll, "msg-1") {
		t.Fatalf("inline receipt leaked finding body: %s", outAll)
	}
	allBytes, err := os.ReadFile(filepath.Join(scratchRoot, "all.jsonl"))
	testutil.FailErr(t, "read all.jsonl", err)
	lines := strings.Split(strings.TrimSuffix(string(allBytes), "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("all.jsonl lines = %d, want 4", len(lines))
	}

	// 3. Explicit offset: 0 key presence is preserved (does NOT trigger all-rows pinning).
	tctx.Invocation.ID = "inv-scan-offset0"
	ctxOff0, _ := tools.WithSaveAsDispatch(context.Background(), "offset0.jsonl")
	_, err = (ResultViews{}).runScanQuery(ctxOff0, map[string]any{
		"scan_ids": []any{"scan-1"},
		"offset":   0,
		"limit":    2,
	}, tctx, coord, nil)
	testutil.FailErr(t, "explicit offset=0 scan export", err)
	off0Bytes, err := os.ReadFile(filepath.Join(scratchRoot, "offset0.jsonl"))
	testutil.FailErr(t, "read offset0.jsonl", err)
	off0Lines := strings.Split(strings.TrimSuffix(string(off0Bytes), "\n"), "\n")
	if len(off0Lines) != 2 {
		t.Fatalf("offset0.jsonl lines = %d, want 2", len(off0Lines))
	}

	// 4. Unstable inventory revision mid-enumeration rejects BEFORE publishing any file!
	unstableCoord := &stubScanExportCoord{
		findings: append([]api.SecurityFinding(nil), findings...),
	}
	unstableCoord.mutateOnQuery = func() {
		unstableCoord.findings = append(unstableCoord.findings, api.SecurityFinding{
			RuleID: "rule-e", Level: api.FindingLevelHigh, Message: "late", Locations: []api.SecurityFindingLocation{{Path: "e.go", StartLine: 50}},
		})
	}
	tctx.Invocation.ID = "inv-scan-unstable"
	ctxUnstable, _ := tools.WithSaveAsDispatch(context.Background(), "unstable.jsonl")
	_, err = (ResultViews{}).runScanQuery(ctxUnstable, map[string]any{"scan_ids": []any{"scan-unstable"}}, tctx, unstableCoord, nil)
	if !toolrejection.IsCode(err, "SCAN_INVENTORY_STALE") {
		t.Fatalf("unstable inventory err = %v, want SCAN_INVENTORY_STALE", err)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchRoot, "unstable.jsonl")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("unstable export must not publish a working file: %v", statErr)
	}

	// 5. Quota-truncated export computes continuation from FIRST OMITTED ROW
	// and resuming with that cursor yields zero gaps and zero duplicates!
	firstTwoBytes := len(lines[0]) + 1 + len(lines[1]) + 1
	tightCtx := tctx
	tightCtx.Invocation.ID = "inv-scan-part1"
	tightCtx.Host.MaxToolSpillBytes = firstTwoBytes + 5 // fits f1+f2, drops f3+f4
	ctxPart1, _ := tools.WithSaveAsDispatch(context.Background(), "part1.jsonl")
	outPart1, err := (ResultViews{}).runScanQuery(ctxPart1, map[string]any{"scan_ids": []any{"scan-1"}}, tightCtx, coord, nil)
	testutil.FailErr(t, "part1 capped scan export", err)

	var envPart1 struct {
		NextCursor string                     `json:"next_cursor"`
		NextOffset int                        `json:"next_offset"`
		Saved      scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal part1 envelope", json.Unmarshal([]byte(outPart1), &envPart1))
	if envPart1.Saved.Complete || !envPart1.Saved.ExportTruncated || envPart1.Saved.Rows == nil || *envPart1.Saved.Rows != 2 {
		t.Fatalf("unexpected part1 receipt: %+v", envPart1.Saved)
	}
	if envPart1.NextOffset != 2 || envPart1.NextCursor == "" {
		t.Fatalf("expected continuation from first omitted row 2, got offset=%d cursor=%q", envPart1.NextOffset, envPart1.NextCursor)
	}

	// Resume from envPart1.NextCursor with full ceiling -> must emit f3, f4 with NO gap or duplicate!
	resumeCtx := tctx
	resumeCtx.Invocation.ID = "inv-scan-part2"
	ctxPart2, _ := tools.WithSaveAsDispatch(context.Background(), "part2.jsonl")
	_, err = (ResultViews{}).runScanQuery(ctxPart2, map[string]any{
		"scan_ids": []any{"scan-1"},
		"cursor":   envPart1.NextCursor,
	}, resumeCtx, coord, nil)
	testutil.FailErr(t, "part2 resumed scan export", err)

	part1Bytes, err := os.ReadFile(filepath.Join(scratchRoot, "part1.jsonl"))
	testutil.FailErr(t, "read part1.jsonl", err)
	part2Bytes, err := os.ReadFile(filepath.Join(scratchRoot, "part2.jsonl"))
	testutil.FailErr(t, "read part2.jsonl", err)
	combined := string(part1Bytes) + string(part2Bytes)
	if combined != string(allBytes) {
		t.Fatalf("resumed export did not match full export byte-for-byte:\ngot:\n%s\nwant:\n%s", combined, string(allBytes))
	}
}
