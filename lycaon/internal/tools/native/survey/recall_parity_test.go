package survey

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSourceHistoryRealDomainAllSixModesParity(t *testing.T) {
	h := newHistoryHarness(t, sourceledger.Timing{})
	h.record(effectSeed{path: "app.go", content: "package app\n\nfunc v1() {}\n", session: "s0", op: api.SourceChangeOpCreate})
	v1 := h.head("app.go").VersionID
	h.beginSession(historySession)
	h.record(effectSeed{path: "app.go", content: "package app\n\nfunc v2() {}\n", op: api.SourceChangeOpWrite})
	v2 := h.head("app.go").VersionID
	h.record(effectSeed{path: "app.go", content: "package app\n\nfunc v3() {}\n", op: api.SourceChangeOpWrite})
	h.record(effectSeed{path: "notes.txt", content: "line one\nline two\n", op: api.SourceChangeOpCreate})

	svc := recall.NewService(h.db, h.dir)
	testutil.FailErr(t, "bind source.history", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		SourceHistory: h.tool.Run,
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, svc))

	tctx := h.tctx
	tctx.Turn.TurnOfferedToolNames = []string{"recall"}
	tctx.Turn.RecallViewGrants = map[string]bool{"source.history": true}
	tctx.Turn.TurnRootCount = 1
	tctx.Turn.TurnRootCountKnown = true

	modes := []struct {
		name   string
		params map[string]any
	}{
		{"overview", map[string]any{"mode": "overview"}},
		{"mine", map[string]any{"mode": "mine"}},
		{"effects paged", map[string]any{"mode": "effects", "path": "app.go", "limit": 2}},
		{"lines", map[string]any{"mode": "lines", "path": "app.go", "start_line": 1, "end_line": 3}},
		{"version", map[string]any{"mode": "version", "path": "app.go", "version_id": v1, "offset": 1, "limit": 5}},
		{"diff explicit", map[string]any{"mode": "diff", "path": "app.go", "version_id": v2, "base_version_id": v1}},
		{"diff baseline", map[string]any{"mode": "diff", "path": "app.go"}},
	}

	var effectsNext *recall.RecordContinuation
	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			legacyRaw, err := h.tool.Run(t.Context(), tc.params, tctx)
			testutil.FailErr(t, "legacy "+tc.name, err)
			var legacyData any
			testutil.FailErr(t, "decode legacy", json.Unmarshal([]byte(legacyRaw), &legacyData))

			recRaw, err := reg.Run(t.Context(), recall.ToolName, map[string]any{
				"record": map[string]any{"view": "source.history", "params": tc.params},
			}, tctx)
			testutil.FailErr(t, "recall "+tc.name, err)
			var recRes recall.Result
			testutil.FailErr(t, "decode recall", json.Unmarshal([]byte(recRaw), &recRes))

			if !reflect.DeepEqual(recRes.Record.Data, legacyData) {
				t.Fatalf("%s parity mismatch:\nrecall=%#v\nlegacy=%#v", tc.name, recRes.Record.Data, legacyData)
			}
			if tc.name == "effects paged" {
				if recRes.Record.NextRequest == nil {
					t.Fatalf("expected canonical next_request for paged effects: %+v", recRes.Record)
				}
				effectsNext = recRes.Record.NextRequest
			}
		})
	}

	// Follow effects NextRequest and verify parity with legacy before_ordinal.
	nextBytes, err := json.Marshal(effectsNext)
	testutil.FailErr(t, "marshal effects next", err)
	var nextArgs map[string]any
	testutil.FailErr(t, "unmarshal effects next", json.Unmarshal(nextBytes, &nextArgs))
	nextParams := nextArgs["record"].(map[string]any)["params"].(map[string]any)
	legacyPage2, err := h.tool.Run(t.Context(), nextParams, tctx)
	testutil.FailErr(t, "legacy effects p2", err)
	recPage2Raw, err := reg.Run(t.Context(), recall.ToolName, nextArgs, tctx)
	testutil.FailErr(t, "recall effects p2", err)
	var legacyP2Data any
	var recP2 recall.Result
	testutil.FailErr(t, "decode legacy p2", json.Unmarshal([]byte(legacyPage2), &legacyP2Data))
	testutil.FailErr(t, "decode recall p2", json.Unmarshal([]byte(recPage2Raw), &recP2))
	if !reflect.DeepEqual(recP2.Record.Data, legacyP2Data) {
		t.Fatalf("effects page 2 mismatch:\nrecall=%#v\nlegacy=%#v", recP2.Record.Data, legacyP2Data)
	}

	// Denied source.history stays denied via help, direct call, and continuation.
	deniedCtx := tctx
	deniedCtx.Turn.TurnOfferedToolNames = []string{"recall"}
	deniedCtx.Turn.RecallViewGrants = nil
	helpOut, err := reg.Run(t.Context(), recall.ToolName, map[string]any{"record": map[string]any{"view": "help"}}, deniedCtx)
	testutil.FailErr(t, "denied help", err)
	if strings.Contains(helpOut, `"source.history"`) {
		t.Fatalf("denied source.history leaked into help: %s", helpOut)
	}
	_, err = reg.Run(t.Context(), recall.ToolName, nextArgs, deniedCtx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != "RECALL_SCOPE_NOT_PERMITTED" {
		t.Fatalf("expected RECALL_SCOPE_NOT_PERMITTED for denied continuation, got %v", err)
	}
}

type memHistoryOutcomes struct {
	records map[string]scratchexport.ExportOutcome
}

func (m *memHistoryOutcomes) RecordExportOutcome(_ context.Context, sessionID, invocationID string, outcome scratchexport.ExportOutcome) error {
	m.records[sessionID+"\x00"+invocationID] = outcome
	return nil
}

func (m *memHistoryOutcomes) LookupExportOutcome(_ context.Context, sessionID, invocationID string) (scratchexport.ExportOutcome, bool, error) {
	rec, ok := m.records[sessionID+"\x00"+invocationID]
	return rec, ok, nil
}

func assertSourceHistoryLinesSubsetSaveAs(
	t *testing.T,
	h *historyHarness,
	reg *tools.DefaultRegistry,
	tctx tools.ToolContext,
	scratchDir string,
) {
	t.Helper()
	linesParams := map[string]any{"mode": "lines", "path": "app.go", "start_line": 2, "end_line": 3}
	expectedLinesRaw, err := h.tool.Run(t.Context(), linesParams, tctx)
	testutil.FailErr(t, "direct source_history lines", err)
	var expectedLinesData any
	testutil.FailErr(t, "decode direct lines", json.Unmarshal([]byte(expectedLinesRaw), &expectedLinesData))

	linesCtx := tctx
	linesCtx.Invocation.ID = "inv-source-history-lines"
	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record":  map[string]any{"view": "source.history", "params": linesParams},
		"save_as": "line-attribution.json",
	}, linesCtx)
	testutil.FailErr(t, "source.history lines save_as", err)
	linesSavedBytes, err := os.ReadFile(filepath.Join(scratchDir, "line-attribution.json"))
	testutil.FailErr(t, "read saved line-attribution.json", err)
	var linesSaved recall.Result
	testutil.FailErr(t, "decode saved lines recall.Result", json.Unmarshal(linesSavedBytes, &linesSaved))
	if linesSaved.Record == nil || !reflect.DeepEqual(linesSaved.Record.Data, expectedLinesData) {
		t.Fatalf("saved decoded lines attribution mismatch:\ngot:  %#v\nwant: %#v", linesSaved.Record, expectedLinesData)
	}
	linesMap, _ := linesSaved.Record.Data.(map[string]any)
	intervals, _ := linesMap["intervals"].([]any)
	if len(intervals) == 0 {
		t.Fatalf("expected nonempty selected line attribution intervals, got %+v", linesMap)
	}
	for _, ivAny := range intervals {
		iv, _ := ivAny.(map[string]any)
		startL, _ := iv["start_line"].(float64)
		endL, _ := iv["end_line"].(float64)
		actor, _ := iv["actor"].(string)
		if strings.TrimSpace(actor) == "" {
			t.Fatalf("expected actor attribution on interval, got %+v", iv)
		}
		if endL < 2 || startL > 3 {
			t.Fatalf("disjoint interval outside [2,3] must be excluded, got %+v", iv)
		}
	}
}

func TestSourceHistorySaveAsRealHandlerSelectedCoordsAndUnavailableEvidence(t *testing.T) {
	h := newHistoryHarness(t, sourceledger.Timing{})
	h.record(effectSeed{path: "app.go", content: "package app\n// line2 v1\n// line3 v1\n// line4 v1\n// line5 v1\n", session: "s0", op: api.SourceChangeOpCreate})
	h.beginSession(historySession)
	h.record(effectSeed{path: "app.go", content: "package app\n// line2 v2\n// line3 v2\n// line4 v1\n// line5 v1\n", op: api.SourceChangeOpWrite})
	v2 := h.head("app.go").VersionID

	var calls atomic.Int32
	svc := recall.NewService(h.db, h.dir)
	testutil.FailErr(t, "bind real source.history", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		SourceHistory: func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
			calls.Add(1)
			return h.tool.Run(ctx, args, tc)
		},
	}))
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register recall", native.RegisterRecallTool(reg, svc))

	scratchDir := t.TempDir()
	metaDir := t.TempDir()
	outcomes := &memHistoryOutcomes{records: map[string]scratchexport.ExportOutcome{}}
	exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	tctx := h.tctx
	tctx.Invocation.ID = "inv-source-history-1"
	tctx.Host.SessionScratchDir = scratchDir
	tctx.Host.SessionScratchExportMetaDir = metaDir
	tctx.Host.MaxToolSpillBytes = 1 << 20
	tctx.Host.ScratchExport = exportSvc
	tctx.Host.AuthorizeScratchWrite = func(context.Context, scratchexport.Destination) error { return nil }
	tctx.Effects.Out = &tools.ToolInvocationOut{}
	tctx.Turn.TurnOfferedToolNames = []string{"recall"}
	tctx.Turn.RecallViewGrants = map[string]bool{"source.history": true}
	tctx.Turn.TurnRootCount = 1
	tctx.Turn.TurnRootCountKnown = true

	// 1. Export a PROPER SUBSET (lines 2..3 of a 5-line recorded version v2) and compare decoded JSON against the reader.
	subsetParams := map[string]any{"mode": "version", "path": "app.go", "version_id": v2, "offset": 2, "limit": 2}
	expectedRaw, err := h.tool.Run(t.Context(), subsetParams, tctx)
	testutil.FailErr(t, "direct source_history subset", err)
	var expectedData any
	testutil.FailErr(t, "decode direct subset", json.Unmarshal([]byte(expectedRaw), &expectedData))

	args := map[string]any{
		"record":  map[string]any{"view": "source.history", "params": subsetParams},
		"save_as": "lines.json",
	}
	raw, err := reg.Run(t.Context(), recall.ToolName, args, tctx)
	testutil.FailErr(t, "source.history version subset save_as", err)
	if calls.Load() != 1 {
		t.Fatalf("source.history calls = %d, want 1", calls.Load())
	}

	var env struct {
		Saved scratchexport.SavedSummary `json:"saved"`
		View  string                     `json:"view"`
	}
	testutil.FailErr(t, "decode compact envelope", json.Unmarshal([]byte(raw), &env))
	if env.Saved.Path != "@scratch/lines.json" || env.View != "source.history" {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	savedBytes, err := os.ReadFile(filepath.Join(scratchDir, "lines.json"))
	testutil.FailErr(t, "read saved lines.json", err)
	var saved recall.Result
	testutil.FailErr(t, "decode saved recall.Result", json.Unmarshal(savedBytes, &saved))
	if saved.Record == nil || saved.Record.View != "source.history" || !reflect.DeepEqual(saved.Record.Data, expectedData) {
		t.Fatalf("saved decoded source.history subset mismatch:\ngot:  %#v\nwant: %#v", saved.Record, expectedData)
	}
	dataMap, _ := saved.Record.Data.(map[string]any)
	if dataMap["path"] != "app.go" || dataMap["version_id"] != v2 {
		t.Fatalf("expected decoded proper subset attribution (app.go @ %s), got %+v", v2, dataMap)
	}
	if strings.Contains(string(savedBytes), "line5") || !strings.Contains(string(savedBytes), "line2 v2") || !strings.Contains(string(savedBytes), "line3 v2") {
		t.Fatalf("expected only selected lines 2..3 (no line5): %s", string(savedBytes))
	}

	// 2. Also export mode="lines" for proper subset [2..3] and verify decoded overlapping
	// intervals match the direct reader, carry actor attribution, and exclude disjoint intervals.
	assertSourceHistoryLinesSubsetSaveAs(t, h, reg, tctx, scratchDir)

	// 3. Replay after removing working copy does not rerun source.history.
	callsBeforeReplay := calls.Load()
	testutil.FailErr(t, "remove lines.json", os.Remove(filepath.Join(scratchDir, "lines.json")))
	replayed, err := reg.Run(t.Context(), recall.ToolName, args, tctx)
	testutil.FailErr(t, "source.history replay", err)
	if replayed != raw || calls.Load() != callsBeforeReplay {
		t.Fatalf("replay mismatch or extra call: calls=%d want=%d replayed=%s", calls.Load(), callsBeforeReplay, replayed)
	}

	// 3. Unknown version rejects with SOURCE_VERSION_NOT_FOUND without publishing a file.
	missingCtx := tctx
	missingCtx.Invocation.ID = "inv-source-history-missing"
	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{
			"view":   "source.history",
			"params": map[string]any{"mode": "version", "path": "app.go", "version_id": "nonexistent-version-id"},
		},
		"save_as": "missing.json",
	}, missingCtx)
	var rej *toolrejection.ToolReject
	if !errors.As(err, &rej) || rej.Code != "SOURCE_VERSION_NOT_FOUND" {
		t.Fatalf("expected SOURCE_VERSION_NOT_FOUND for unknown version_id, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(scratchDir, "missing.json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unknown version must not publish scratch file, stat err = %v", statErr)
	}

	// 4. Actual unavailable evidence (retained blobs dropped for recorded v2) rejects with
	// SOURCE_VERSION_UNAVAILABLE without publishing a file.
	testutil.FailErr(t, "drop retained blobs", filepath.WalkDir(h.blobs, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		return os.Remove(path)
	}))
	unavailCtx := tctx
	unavailCtx.Invocation.ID = "inv-source-history-unavail"
	_, err = reg.Run(t.Context(), recall.ToolName, map[string]any{
		"record": map[string]any{
			"view":   "source.history",
			"params": map[string]any{"mode": "version", "path": "app.go", "version_id": v2},
		},
		"save_as": "unavail.json",
	}, unavailCtx)
	rej = nil
	if !errors.As(err, &rej) || rej.Code != "SOURCE_VERSION_UNAVAILABLE" {
		t.Fatalf("expected SOURCE_VERSION_UNAVAILABLE for dropped blob version, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(scratchDir, "unavail.json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unavailable evidence must not publish scratch file, stat err = %v", statErr)
	}
}
