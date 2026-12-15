package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExportRecallResultOriginBoundToIncludedRecordsAndConservativeCustody(t *testing.T) {
	scratchRoot := t.TempDir()
	hostMetaRoot := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	tctx := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-rec-1"},
		Identity: tools.InvocationIdentity{
			SessionID:  "sess-rec",
			MessageID:  "msg-rec-1",
			ToolCallID: "rec-call-1",
		},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchRoot,
			SessionScratchExportMetaDir: hostMetaRoot,
			ScratchExport:               svc,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
			MaxToolSpillBytes:           64 << 20,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}

	// 1. Mixed-origin unwindowed evidence query binds CustodyMixed + per-record
	// provenance and NEVER marks transformed JSON as exact source.
	res := &recall.Result{
		Resolution:  recall.ResolutionMatched,
		ScopeStated: "subtree",
		QueryStated: "auth",
		Count:       recall.Count{Value: 2, Relation: recall.RelationExact},
		Hits: []recall.Hit{
			{HitID: "h1", Handle: "read#1", Kind: "source_read", Tool: "read", Path: "auth.go", Body: []string{"func Auth() {}"}},
			{HitID: "h2", Handle: "fetch_url#2", Kind: "web_fetch", Tool: "fetch_url", URL: "https://docs.example.test/auth", Untrusted: true, Body: []string{"external doc body that is longer"}},
		},
	}
	out, err := exportRecallResult(context.Background(), tctx, "mixed.json", res, 0)
	testutil.FailErr(t, "exportRecallResult mixed", err)

	var env struct {
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal recall saved envelope", json.Unmarshal([]byte(out), &env))
	if env.Saved.Path != "@scratch/mixed.json" || env.Saved.Format != scratchexport.FormatJSON || !env.Saved.Complete {
		t.Fatalf("unexpected saved summary: %+v", env.Saved)
	}
	if env.Saved.Rows == nil || *env.Saved.Rows != 2 || env.Saved.OriginalTotal == nil || *env.Saved.OriginalTotal != 2 {
		t.Fatalf("unexpected row/total counts: %+v", env.Saved)
	}

	assess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-rec", "mixed.json", true)
	testutil.FailErr(t, "inspect mixed.json custody", err)
	if !assess.Found || assess.Custody != scratchexport.CustodyMixed || !assess.ExternalUntrusted || assess.ExactMappingValid {
		t.Fatalf("transformed JSON must preserve CustodyMixed and ExactMappingValid=false: %+v", assess)
	}
	if !slices.Equal(assess.SourceURLs, []string{"https://docs.example.test/auth"}) {
		t.Fatalf("source URLs = %v, want [https://docs.example.test/auth]", assess.SourceURLs)
	}

	// 2. Origin is bound ONLY to included records AFTER framing: under a tight
	// ceiling that includes only hit 0 (local) and drops hit 1 (external),
	// provenance must reflect ONLY hit 0 (CustodyLocal, 0 external URLs) and
	// emit an actionable continuation!
	fullBytes, err := os.ReadFile(filepath.Join(scratchRoot, "mixed.json"))
	testutil.FailErr(t, "read mixed.json", err)
	tightCtx := tctx
	tightCtx.Invocation.ID = "inv-rec-partial"
	tightCtx.Host.MaxToolSpillBytes = len(fullBytes) - 40 // forces drop of hit 1
	partOut, err := exportRecallResult(context.Background(), tightCtx, "partial.json", res, 0)
	testutil.FailErr(t, "exportRecallResult partial", err)
	var partEnv struct {
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	testutil.FailErr(t, "unmarshal partial envelope", json.Unmarshal([]byte(partOut), &partEnv))
	if partEnv.Saved.Complete || !partEnv.Saved.ExportTruncated || partEnv.Saved.Rows == nil || *partEnv.Saved.Rows != 1 {
		t.Fatalf("expected 1 included hit on partial export, got %+v", partEnv.Saved)
	}
	if partEnv.Saved.Continuation == nil {
		t.Fatalf("expected actionable continuation on partial export: %+v", partEnv.Saved)
	}
	partAssess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-rec", "partial.json", true)
	testutil.FailErr(t, "inspect partial.json custody", err)
	if !partAssess.Found || partAssess.Custody != scratchexport.CustodyLocal || partAssess.ExternalUntrusted || len(partAssess.SourceURLs) != 0 || len(partAssess.Record.Ranges) != 1 {
		t.Fatalf("omitted external hit leaked into partial.json provenance: %+v", partAssess)
	}

	// 3. History and mixed record views preserve conservative mixed/external custody.
	tctx.Invocation.ID = "inv-rec-history"
	histRes := &recall.Result{
		Resolution: recall.ResolutionMatched,
		History:    &recall.HistoryPage{},
	}
	_, err = exportRecallResult(context.Background(), tctx, "history.json", histRes, 0)
	testutil.FailErr(t, "exportRecallResult history", err)
	histAssess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-rec", "history.json", true)
	testutil.FailErr(t, "inspect history.json custody", err)
	if !histAssess.Found || !histAssess.ExternalUntrusted || histAssess.Custody != scratchexport.CustodyMixed || histAssess.ExactMappingValid {
		t.Fatalf("history export must preserve conservative mixed custody and ExactMappingValid=false: %+v", histAssess)
	}

	tctx.Invocation.ID = "inv-rec-worker-history"
	recRes := &recall.Result{
		Resolution: recall.ResolutionMatched,
		Record:     &recall.RecordResult{View: "worker.history", Data: map[string]any{"events": []any{}}},
	}
	_, err = exportRecallResult(context.Background(), tctx, "worker-history.json", recRes, 0)
	testutil.FailErr(t, "exportRecallResult worker.history", err)
	recAssess, err := svc.Inspect(hostMetaRoot, scratchRoot, "sess-rec", "worker-history.json", true)
	testutil.FailErr(t, "inspect worker-history.json custody", err)
	if !recAssess.Found || !recAssess.ExternalUntrusted || recAssess.Custody != scratchexport.CustodyMixed || recAssess.ExactMappingValid {
		t.Fatalf("worker.history export must preserve conservative mixed custody: %+v", recAssess)
	}

	// 4. Late publication failure on a large ExportMode result preserves the
	// ordinary bounded inline response and retry info WITHOUT broadening inline
	// exposure (no 120-line complete bodies, capped to DefaultLimit=20),
	// WITHOUT extra SourceContext attribution, and WITHOUT issuing another call.
	bigHits := make([]recall.Hit, 25)
	longBody := make([]string, 120)
	for i := range longBody {
		longBody[i] = fmt.Sprintf("complete-retained-body-line-%03d", i+1)
	}
	for i := range bigHits {
		bigHits[i] = recall.Hit{
			HitID:         fmt.Sprintf("big-%02d", i+1),
			Handle:        fmt.Sprintf("read#%d", i+1),
			SessionID:     "sess-rec",
			Kind:          "source_read",
			Tool:          "read",
			Path:          fmt.Sprintf("file%02d.go", i+1),
			Body:          longBody,
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{{ProjectID: "p1", RootID: "r1", Path: fmt.Sprintf("file%02d.go", i+1), EntryKind: api.NavigationEntryKindFile}}},
		}
	}
	bigRes := &recall.Result{
		Resolution:  recall.ResolutionMatched,
		ScopeStated: "subtree",
		QueryStated: "big",
		Count:       recall.Count{Value: len(bigHits), Relation: recall.RelationExact},
		Hits:        bigHits,
	}
	// Pre-create the destination so PublishSaveAs fails late with ErrDestinationExists.
	testutil.FailErr(t, "seed existing late-fail.json", os.WriteFile(filepath.Join(scratchRoot, "late-fail.json"), []byte("occupied"), 0o600))
	failCtx := tctx
	failCtx.Invocation.ID = "inv-rec-late-fail"
	failCtx.Effects.Out = &tools.ToolInvocationOut{}
	lateOut, err := exportRecallResult(context.Background(), failCtx, "late-fail.json", bigRes, 0)
	testutil.FailErr(t, "exportRecallResult late publication failure", err)
	if strings.Contains(lateOut, "complete-retained-body-line-120") {
		t.Fatalf("late publication failure broadened inline exposure with full retained body")
	}
	var lateEnv struct {
		Hits        []recall.Hit `json:"hits"`
		Truncated   bool         `json:"truncated"`
		ExportError struct {
			Code               string `json:"code"`
			Path               string `json:"path"`
			OperationCompleted bool   `json:"operation_completed"`
			RerunOperation     bool   `json:"rerun_operation"`
			ExportAction       string `json:"export_action"`
			Detail             string `json:"detail"`
		} `json:"export_error"`
	}
	testutil.FailErr(t, "unmarshal late failure fallback", json.Unmarshal([]byte(lateOut), &lateEnv))
	if len(lateEnv.Hits) != recall.DefaultLimit || !lateEnv.Truncated {
		t.Fatalf("expected ordinary bounded inline fallback (%d hits, truncated=true), got %d hits truncated=%v", recall.DefaultLimit, len(lateEnv.Hits), lateEnv.Truncated)
	}
	for i, h := range lateEnv.Hits {
		if len(h.Body) != 0 {
			t.Fatalf("hit %d unexpectedly carried inline body when len(hits)=%d > BodyInlineMaxHits", i, len(lateEnv.Hits))
		}
	}
	if lateEnv.ExportError.Code != "SCRATCH_EXPORT_DESTINATION_EXISTS" ||
		lateEnv.ExportError.Path != "@scratch/late-fail.json" ||
		!lateEnv.ExportError.OperationCompleted ||
		lateEnv.ExportError.RerunOperation ||
		lateEnv.ExportError.ExportAction != "choose_new_destination" {
		t.Fatalf("unexpected non-rerunning export_error on late failure: %+v", lateEnv.ExportError)
	}
	if strings.Contains(lateEnv.ExportError.Detail, scratchRoot) || strings.Contains(lateOut, scratchRoot) {
		t.Fatalf("export_error leaked raw host scratch path %q in provider envelope: %s", scratchRoot, lateOut)
	}
	// Verify SourceContext attribution was NOT broadened to omitted hits 21..25.
	if failCtx.Effects.Out.SourceContext != nil {
		for _, loc := range failCtx.Effects.Out.SourceContext.Locations {
			if loc.Path == "file25.go" {
				t.Fatalf("late publication failure attributed omitted hit beyond bounded inline window: %+v", loc)
			}
		}
	}
}

func TestA8LiveGenerationOverwriteRetainedCopyInlineCaptureAndNoSaveParity(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	scratchRoot := t.TempDir()
	metaRoot := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "a8.db"))
	testdbseed.InsertSession(t, sqlDB, "sess-a8", testdbseed.DefaultProjectID)

	quota := scratchexport.NewSessionQuota(1 << 20)
	exportSvc := scratchexport.NewService(quota, nil)
	liveGenPath := filepath.Join(dir, "live-generation.txt")
	testutil.FailErr(t, "write live gen 1", os.WriteFile(liveGenPath, []byte("gen1-live-chunk\n"), 0o600))

	var liveCalls atomic.Int32
	var inlineCalls atomic.Int32

	reg := tools.NewDefaultRegistry()
	recallSvc := recall.NewService(sqlDB, "")
	recallSvc.SetRecordAuthorizer(TurnReachRecordAuthorizer(recallSvc.RecordRegistry()))
	recallSvc.SetRecordOperationGate(allowAllRecallGate)
	testutil.FailErr(t, "BindRecallDomainViews", BindRecallDomainViews(recallSvc, DomainViewBindings{
		JobOutput: func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
			liveCalls.Add(1)
			raw, err := os.ReadFile(liveGenPath)
			if err != nil {
				return "", err
			}
			doc := map[string]any{
				"handle":      args["handle"],
				"running":     true,
				"cursor":      "0",
				"next_cursor": "16",
				"chunks":      []string{string(raw)},
			}
			b, err := json.Marshal(doc)
			return string(b), err
		},
		SourceHistory: func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
			inlineCalls.Add(1)
			return `{"mode":"effects","path":"main.go","effects":[{"ordinal":7,"op":"write"}],"next_before_ordinal":7}`, nil
		},
	}))
	testutil.FailErr(t, "RegisterRecallTool", RegisterRecallTool(reg, recallSvc))

	offered := []string{"recall", "command"}
	plan := toolsurface.Compile(offered, nil)
	makeCtx := func(invID string) (context.Context, tools.ToolContext) {
		tc := tools.ToolContext{
			Invocation: tools.Invocation{ID: invID},
			Identity:   tools.InvocationIdentity{SessionID: "sess-a8", ProjectID: testdbseed.DefaultProjectID, ToolCallID: invID},
			Effects:    tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
			Host: tools.InvocationHost{
				SessionScratchDir:           scratchRoot,
				SessionScratchExportMetaDir: metaRoot,
				ScratchExport:               exportSvc,
				AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
			},
			Turn: tools.InvocationTurn{
				TurnOfferedToolNames: offered,
				TurnToolPlan:         plan,
				RecallViewGrants:     map[string]bool{"job.output": true, "source.history": true},
				TurnRootCount:        1,
				TurnRootCountKnown:   true,
			},
		}
		return toolreach.WithRequest(ctx, tools.TurnReach(tc)), tc
	}

	// 1. Live generation overwrite after consuming save_as read:
	// direct save_as captures gen1 + cursor/status at invocation time (1 call);
	// overwriting liveGenPath to gen2 afterward does NOT alter the saved file!
	liveCtx, liveTC := makeCtx("inv-a8-live")
	liveEnvRaw, err := reg.Run(liveCtx, recall.ToolName, map[string]any{
		"record":  map[string]any{"view": "job.output", "params": map[string]any{"handle": "job-live-1", "cursor": "0"}},
		"save_as": "live-capture.json",
	}, liveTC)
	testutil.FailErr(t, "recall job.output save_as", err)
	if liveCalls.Load() != 1 {
		t.Fatalf("live consuming producer called %d times, want 1", liveCalls.Load())
	}
	if !strings.Contains(liveEnvRaw, `"@scratch/live-capture.json"`) {
		t.Fatalf("live save_as response missing saved path: %s", liveEnvRaw)
	}
	testutil.FailErr(t, "overwrite live generation to gen2", os.WriteFile(liveGenPath, []byte("gen2-overwritten-later\n"), 0o600))

	liveSavedBytes, err := os.ReadFile(filepath.Join(scratchRoot, "live-capture.json"))
	testutil.FailErr(t, "read live-capture.json", err)
	if !json.Valid(liveSavedBytes) || !strings.Contains(string(liveSavedBytes), "gen1-live-chunk") ||
		!strings.Contains(string(liveSavedBytes), `"next_cursor":"16"`) ||
		strings.Contains(string(liveSavedBytes), "gen2-overwritten-later") {
		t.Fatalf("live-capture.json failed to preserve gen1 snapshot after live overwrite: %s", string(liveSavedBytes))
	}
	liveSum := sha256.Sum256(liveSavedBytes)
	liveAssess, err := exportSvc.Inspect(metaRoot, scratchRoot, "sess-a8", "live-capture.json", true)
	testutil.FailErr(t, "Inspect live-capture.json", err)
	if !liveAssess.Found || liveAssess.Mutated || liveAssess.Record.SHA256 != hex.EncodeToString(liveSum[:]) || liveAssess.Record.Format != scratchexport.FormatJSON {
		t.Fatalf("unexpected live-capture.json metadata: %+v", liveAssess)
	}

	// 2. Retained file copy after the fact under normal write authorization and quota:
	// denied write authority rejects the copy; authorized copy charges normal
	// scratch quota, preserves exact digest & custody, and NEVER reruns the producer!
	copyDest, err := scratchexport.NormalizeDestination("retained-copy.json")
	testutil.FailErr(t, "normalize retained-copy.json", err)
	if _, denyErr := exportSvc.Preflight(ctx, "sess-a8", scratchRoot, "retained-copy.json", func(context.Context, scratchexport.Destination) error {
		return scratchexport.ErrWriteNotAuthorized
	}); denyErr == nil {
		t.Fatal("expected denied write authorization to reject retained copy")
	}
	availBeforeCopy, err := quota.Available(ctx, "sess-a8")
	testutil.FailErr(t, "quota before retained copy", err)
	if _, authErr := exportSvc.Preflight(ctx, "sess-a8", scratchRoot, copyDest.RelPath, func(context.Context, scratchexport.Destination) error {
		return nil
	}); authErr != nil {
		t.Fatalf("authorized preflight for retained copy failed: %v", authErr)
	}
	copyRes, err := quota.Reserve(ctx, "sess-a8", int64(len(liveSavedBytes)))
	testutil.FailErr(t, "reserve quota for retained copy", err)
	retainedCopyPath := filepath.Join(scratchRoot, copyDest.RelPath)
	testutil.FailErr(t, "copy retained artifact bytes", os.WriteFile(retainedCopyPath, liveSavedBytes, 0o600))
	testutil.FailErr(t, "commit quota for retained copy", quota.Commit(ctx, copyRes, int64(len(liveSavedBytes))))
	_, err = exportSvc.RecordDerivedCopy(metaRoot, scratchRoot, liveAssess.Record, copyDest.RelPath, true)
	testutil.FailErr(t, "RecordDerivedCopy retained-copy.json", err)
	if liveCalls.Load() != 1 {
		t.Fatalf("retained file copy re-invoked producer: calls=%d, want 1", liveCalls.Load())
	}
	availAfterCopy, err := quota.Available(ctx, "sess-a8")
	testutil.FailErr(t, "quota after retained copy", err)
	if availAfterCopy != availBeforeCopy-int64(len(liveSavedBytes)) {
		t.Fatalf("retained copy quota delta = %d, want %d", availBeforeCopy-availAfterCopy, len(liveSavedBytes))
	}
	copyAssess, err := exportSvc.Inspect(metaRoot, scratchRoot, "sess-a8", copyDest.RelPath, true)
	testutil.FailErr(t, "Inspect retained-copy.json", err)
	if !copyAssess.Found || copyAssess.Mutated || copyAssess.Record.SHA256 != liveAssess.Record.SHA256 || copyAssess.Custody != liveAssess.Custody {
		t.Fatalf("retained copy did not preserve digest/custody: %+v vs %+v", copyAssess, liveAssess)
	}

	// 3. Entirely inline response export vs 4. Explicit no-save parity:
	// First call WITHOUT save_as establishes baseline; second call WITH save_as
	// exports the compact inline response directly (invocation count == 1 each)
	// and baseline call creates ZERO scratch files.
	entriesBefore, err := os.ReadDir(scratchRoot)
	testutil.FailErr(t, "readdir before no-save", err)
	noSaveCtx, noSaveTC := makeCtx("inv-a8-nosave")
	baselineRaw, err := reg.Run(noSaveCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "source.history", "params": map[string]any{"path": "main.go"}},
	}, noSaveTC)
	testutil.FailErr(t, "recall source.history without save_as", err)
	entriesAfterNoSave, err := os.ReadDir(scratchRoot)
	testutil.FailErr(t, "readdir after no-save", err)
	if len(entriesAfterNoSave) != len(entriesBefore) {
		t.Fatalf("omitted save_as created unexpected scratch files: before=%d after=%d", len(entriesBefore), len(entriesAfterNoSave))
	}
	if !strings.Contains(baselineRaw, `"main.go"`) || strings.Contains(baselineRaw, `"saved"`) {
		t.Fatalf("no-save baseline response unexpected: %s", baselineRaw)
	}
	if inlineCalls.Load() != 1 {
		t.Fatalf("no-save inline producer calls = %d, want 1", inlineCalls.Load())
	}

	inlineCtx, inlineTC := makeCtx("inv-a8-inline")
	inlineEnvRaw, err := reg.Run(inlineCtx, recall.ToolName, map[string]any{
		"record":  map[string]any{"view": "source.history", "params": map[string]any{"path": "main.go"}},
		"save_as": "inline-capture.json",
	}, inlineTC)
	testutil.FailErr(t, "recall source.history with save_as", err)
	if inlineCalls.Load() != 2 {
		t.Fatalf("inline save_as producer calls = %d, want 2 (1 no-save + 1 save_as)", inlineCalls.Load())
	}
	if !strings.Contains(inlineEnvRaw, `"@scratch/inline-capture.json"`) {
		t.Fatalf("inline save_as response missing saved path: %s", inlineEnvRaw)
	}
	inlineSavedBytes, err := os.ReadFile(filepath.Join(scratchRoot, "inline-capture.json"))
	testutil.FailErr(t, "read inline-capture.json", err)
	if string(inlineSavedBytes) != baselineRaw {
		t.Fatalf("inline save_as bytes diverged from no-save baseline:\nsaved:    %s\nbaseline: %s", string(inlineSavedBytes), baselineRaw)
	}
	inlineSum := sha256.Sum256(inlineSavedBytes)
	inlineAssess, err := exportSvc.Inspect(metaRoot, scratchRoot, "sess-a8", "inline-capture.json", true)
	testutil.FailErr(t, "Inspect inline-capture.json", err)
	if !inlineAssess.Found || inlineAssess.Mutated || inlineAssess.Record.SHA256 != hex.EncodeToString(inlineSum[:]) || inlineAssess.Record.Format != scratchexport.FormatJSON {
		t.Fatalf("unexpected inline-capture.json metadata: %+v", inlineAssess)
	}
}
