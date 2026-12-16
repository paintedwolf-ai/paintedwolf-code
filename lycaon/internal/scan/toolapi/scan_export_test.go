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
	queryCount    atomic.Int32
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

func (s *stubScanExportCoord) Summary(_ context.Context, scanID string) (*api.CodeScan, error) {
	return &api.CodeScan{
		ID:            scanID,
		Status:        api.CodeScanStatusComplete,
		FindingsCount: len(s.findings),
	}, nil
}

func (s *stubScanExportCoord) Query(_ context.Context, req scanbase.QueryRequest) (*api.ScanQueryResponse, error) {
	s.queryCount.Add(1)
	return scanbase.QuerySecurityFindings(req.ScanID, s.findings, nil, req)
}

// fileOutcomeStore persists ExportOutcome records to a JSON file so tests can
// reconstruct a fresh scratchexport.Service to exercise replay across restart.
type fileOutcomeStore struct {
	path string
}

func (f *fileOutcomeStore) load() map[string]scratchexport.ExportOutcome {
	out := make(map[string]scratchexport.ExportOutcome)
	raw, err := os.ReadFile(f.path)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	return out
}

func (f *fileOutcomeStore) RecordExportOutcome(_ context.Context, sessionID, invocationID string, outcome scratchexport.ExportOutcome) error {
	m := f.load()
	m[sessionID+"\x00"+invocationID] = outcome
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(f.path, raw, 0o600)
}

func (f *fileOutcomeStore) LookupExportOutcome(_ context.Context, sessionID, invocationID string) (scratchexport.ExportOutcome, bool, error) {
	m := f.load()
	rec, ok := m[sessionID+"\x00"+invocationID]
	return rec, ok, nil
}

//nolint:funlen // End-to-end scan.findings JSONL export, offset stability, and replay matrix.
func TestScanFindingsExportJSONLOffsetZeroStabilityAndResumeFromFirstOmitted(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	outcomeStore := &fileOutcomeStore{path: filepath.Join(t.TempDir(), "outcomes.json")}
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomeStore)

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
		{RuleID: "rule-a", Level: api.FindingLevelHigh, Message: "msg-1", Locations: []api.SecurityFindingLocation{{URI: "a.go", StartLine: 10}}},
		{RuleID: "rule-b", Level: api.FindingLevelMedium, Message: "msg-2", Locations: []api.SecurityFindingLocation{{URI: "b.go", StartLine: 20}}},
		{RuleID: "rule-c", Level: api.FindingLevelLow, Message: "msg-3", Locations: []api.SecurityFindingLocation{{URI: "c.go", StartLine: 30}}},
		{RuleID: "rule-d", Level: api.FindingLevelLow, Message: "msg-4", Locations: []api.SecurityFindingLocation{{URI: "d.go", StartLine: 40}}},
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
			RuleID: "rule-e", Level: api.FindingLevelHigh, Message: "late", Locations: []api.SecurityFindingLocation{{URI: "e.go", StartLine: 50}},
		})
	}
	tctx.Invocation.ID = "inv-scan-unstable"
	ctxUnstable, _ := tools.WithSaveAsDispatch(context.Background(), "unstable.jsonl")
	_, err = (ResultViews{}).runScanQuery(ctxUnstable, map[string]any{"scan_ids": []any{"scan-unstable"}}, tctx, unstableCoord, nil)
	var unstableRej *toolrejection.ToolReject
	if !errors.As(err, &unstableRej) || unstableRej.Code != "SCAN_INVENTORY_STALE" {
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
		NextCursor        string                     `json:"next_cursor"`
		NextOffset        int                        `json:"next_offset"`
		InventoryRevision string                     `json:"inventory_revision"`
		Saved             scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal part1 envelope", json.Unmarshal([]byte(outPart1), &envPart1))
	if envPart1.Saved.Complete || !envPart1.Saved.ExportTruncated || envPart1.Saved.Rows == nil || *envPart1.Saved.Rows != 2 {
		t.Fatalf("unexpected part1 receipt: %+v", envPart1.Saved)
	}
	if envPart1.NextOffset != 2 || envPart1.NextCursor == "" || envPart1.InventoryRevision == "" {
		t.Fatalf("expected continuation + inventory_revision from first omitted row 2, got offset=%d cursor=%q rev=%q", envPart1.NextOffset, envPart1.NextCursor, envPart1.InventoryRevision)
	}

	// Capture part1 bytes before testing removal + replay across restart.
	part1Bytes, err := os.ReadFile(filepath.Join(scratchRoot, "part1.jsonl"))
	testutil.FailErr(t, "read part1.jsonl", err)

	// 5a. Replay the truncated scan export across a RESTARTED Service AND AFTER
	// removing part1.jsonl from scratch: must preserve next_cursor, next_offset,
	// and inventory_revision, must NOT increment producer counters (getCount /
	// queryCount), and must NOT recreate the removed working copy!
	testutil.FailErr(t, "remove part1.jsonl before replay", os.Remove(filepath.Join(scratchRoot, "part1.jsonl")))
	getsBeforeReplay := coord.getCount.Load()
	queriesBeforeReplay := coord.queryCount.Load()

	restartedSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomeStore)
	replayCtx := tightCtx
	replayCtx.Host.ScratchExport = restartedSvc
	ctxReplay, _ := tools.WithSaveAsDispatch(context.Background(), "part1.jsonl")
	replayedPart1, err := (ResultViews{}).runScanQuery(ctxReplay, map[string]any{"scan_ids": []any{"scan-1"}}, replayCtx, coord, nil)
	testutil.FailErr(t, "replayed part1 across restart after removal", err)
	if replayedPart1 != outPart1 {
		t.Fatalf("replayed truncated scan envelope lost fidelity:\ngot:  %s\nwant: %s", replayedPart1, outPart1)
	}
	if coord.getCount.Load() != getsBeforeReplay || coord.queryCount.Load() != queriesBeforeReplay {
		t.Fatalf("replay re-invoked scan producer: gets %d->%d queries %d->%d", getsBeforeReplay, coord.getCount.Load(), queriesBeforeReplay, coord.queryCount.Load())
	}
	if _, statErr := os.Lstat(filepath.Join(scratchRoot, "part1.jsonl")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("replay must NOT recreate removed part1.jsonl, lstat err = %v", statErr)
	}

	// Resume from the REPLAYED next_cursor with full ceiling -> must emit f3, f4 with NO gap or duplicate!
	var replayedEnv struct {
		NextCursor string `json:"next_cursor"`
	}
	testutil.FailErr(t, "unmarshal replayedPart1", json.Unmarshal([]byte(replayedPart1), &replayedEnv))
	resumeCtx := tctx
	resumeCtx.Invocation.ID = "inv-scan-part2"
	ctxPart2, _ := tools.WithSaveAsDispatch(context.Background(), "part2.jsonl")
	_, err = (ResultViews{}).runScanQuery(ctxPart2, map[string]any{
		"scan_ids": []any{"scan-1"},
		"cursor":   replayedEnv.NextCursor,
	}, resumeCtx, coord, nil)
	testutil.FailErr(t, "part2 resumed scan export", err)

	part2Bytes, err := os.ReadFile(filepath.Join(scratchRoot, "part2.jsonl"))
	testutil.FailErr(t, "read part2.jsonl", err)
	combined := string(part1Bytes) + string(part2Bytes)
	if combined != string(allBytes) {
		t.Fatalf("resumed export did not match full export byte-for-byte:\ngot:\n%s\nwant:\n%s", combined, string(allBytes))
	}

	// 6. Prior export failure AFTER successful consumption (ceiling too small for
	// even 1 finding): returns bounded inline response with export_error, and
	// replaying across restart returns that recorded response WITHOUT turning it
	// into a fresh tool rejection and WITHOUT re-invoking the producer!
	tinyCtx := tctx
	tinyCtx.Invocation.ID = "inv-scan-post-fail"
	tinyCtx.Host.MaxToolSpillBytes = 10 // smaller than any finding row
	ctxTiny, _ := tools.WithSaveAsDispatch(context.Background(), "tiny-fail.jsonl")
	tinyOut, err := (ResultViews{}).runScanQuery(ctxTiny, map[string]any{"scan_ids": []any{"scan-1"}}, tinyCtx, coord, nil)
	testutil.FailErr(t, "post-consumption export failure must preserve operation success", err)
	if !strings.Contains(tinyOut, `"export_error"`) {
		t.Fatalf("expected export_error attached to bounded operation outcome: %s", tinyOut)
	}
	getsBeforeFailReplay := coord.getCount.Load()
	queriesBeforeFailReplay := coord.queryCount.Load()

	tinyReplayCtx := tinyCtx
	tinyReplayCtx.Host.ScratchExport = scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomeStore)
	ctxTinyReplay, _ := tools.WithSaveAsDispatch(context.Background(), "tiny-fail.jsonl")
	tinyReplayed, err := (ResultViews{}).runScanQuery(ctxTinyReplay, map[string]any{"scan_ids": []any{"scan-1"}}, tinyReplayCtx, coord, nil)
	testutil.FailErr(t, "replay of prior post-consumption export failure must NOT become a fresh tool rejection", err)
	if tinyReplayed != tinyOut {
		t.Fatalf("replayed post-consumption failure response differed:\ngot:  %s\nwant: %s", tinyReplayed, tinyOut)
	}
	if coord.getCount.Load() != getsBeforeFailReplay || coord.queryCount.Load() != queriesBeforeFailReplay {
		t.Fatalf("post-consumption failure replay re-invoked producer: gets %d->%d queries %d->%d", getsBeforeFailReplay, coord.getCount.Load(), queriesBeforeFailReplay, coord.queryCount.Load())
	}
}
