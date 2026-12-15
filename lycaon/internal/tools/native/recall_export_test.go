package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

//nolint:funlen // End-to-end recall export origin binding, mixed custody, and late failure check.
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

//nolint:funlen // End-to-end consuming recall job.output export and live generation overwrite check.
func TestA8LiveGenerationOverwriteConsumingRecallJobOutput(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	scratchRoot := t.TempDir()
	outputRoot := t.TempDir()
	metaRoot := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "a8-live.db"))
	testdbseed.InsertSession(t, sqlDB, "sess-a8-live", testdbseed.DefaultProjectID)

	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	bg.SetLiveOutputSink(&parityLiveOutputSink{dirs: map[string]string{"sess-a8-live": outputRoot}})
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })

	p1 := make(chan struct{})
	rel := make(chan struct{})
	done := make(chan struct{})
	var closeRelOnce sync.Once
	releaseJob := func() {
		closeRelOnce.Do(func() { close(rel) })
	}
	handle, err := bg.StartProgram(ctx, bgprocess.ProgramJobSpec{
		SessionID:   "sess-a8-live",
		ProjectID:   testdbseed.DefaultProjectID,
		CommandLine: "a8-live-job",
		OriginTool:  "command",
		ToolCallID:  "call-a8-live",
		Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			defer close(done)
			_, _ = io.WriteString(stdout, "gen1-live-chunk\n")
			close(p1)
			<-rel
			_, _ = io.WriteString(stdout, "gen2-after-cursor\n")
			return bgprocess.ProgramJobResult{ExitCode: 0}, nil
		},
	})
	testutil.FailErr(t, "StartProgram", err)
	t.Cleanup(func() {
		releaseJob()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	select {
	case <-p1:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background job gen1 output")
	}
	waitForLiveOutputContains(t, outputRoot, scratch.JobOutputsSubdir, handle, "output.txt", "gen1-live-chunk\n")

	var jobCalls atomic.Int32
	cmdOutTool := &command.CommandOutputTool{Registry: bg}
	exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	reg := tools.NewDefaultRegistry()
	recallSvc := recall.NewService(sqlDB, "")
	recallSvc.SetRecordAuthorizer(TurnReachRecordAuthorizer(recallSvc.RecordRegistry()))
	recallSvc.SetRecordOperationGate(allowAllRecallGate)
	testutil.FailErr(t, "BindRecallDomainViews", BindRecallDomainViews(recallSvc, DomainViewBindings{
		JobOutput: func(c context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
			jobCalls.Add(1)
			return cmdOutTool.Run(c, a, tc)
		},
	}))
	testutil.FailErr(t, "RegisterRecallTool", RegisterRecallTool(reg, recallSvc))

	offered := []string{"recall", "command"}
	plan := toolsurface.Compile(offered, nil)
	makeCtx := func(invID string) (context.Context, tools.ToolContext) {
		tc := tools.ToolContext{
			Invocation: tools.Invocation{ID: invID},
			Identity:   tools.InvocationIdentity{SessionID: "sess-a8-live", ProjectID: testdbseed.DefaultProjectID, ToolCallID: invID},
			Effects:    tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
			Host: tools.InvocationHost{
				SessionScratchDir:           scratchRoot,
				SessionOutputDir:            outputRoot,
				SessionScratchExportMetaDir: metaRoot,
				ScratchExport:               exportSvc,
				AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
			},
			Turn: tools.InvocationTurn{
				TurnOfferedToolNames: offered,
				TurnToolPlan:         plan,
				RecallViewGrants:     map[string]bool{"job.output": true},
				TurnRootCount:        1,
				TurnRootCountKnown:   true,
			},
		}
		return toolreach.WithRequest(ctx, tools.TurnReach(tc)), tc
	}

	// 1. Capture live generation 1 through registered recall job.output with save_as.
	liveCtx, liveTC := makeCtx("inv-a8-live-1")
	liveEnvRaw, err := reg.Run(liveCtx, recall.ToolName, map[string]any{
		"record":  map[string]any{"view": "job.output", "params": map[string]any{"handle": handle, "cursor": "0"}},
		"save_as": "live-capture.json",
	}, liveTC)
	testutil.FailErr(t, "recall job.output save_as", err)
	if jobCalls.Load() != 1 {
		t.Fatalf("consuming job.output called %d times, want 1", jobCalls.Load())
	}
	if !strings.Contains(liveEnvRaw, `"@scratch/live-capture.json"`) {
		t.Fatalf("live save_as response missing saved path: %s", liveEnvRaw)
	}

	// Decode the saved envelope and verify gen-1 bytes, running=true, and real cursor advance.
	liveSavedBytes, err := os.ReadFile(filepath.Join(scratchRoot, "live-capture.json"))
	testutil.FailErr(t, "read live-capture.json", err)
	savedRec := decodeRecallRecordEnvelope(t, string(liveSavedBytes), "job.output")
	savedData, ok := savedRec.Data.(map[string]any)
	if !ok {
		t.Fatalf("saved job.output data type = %T, want map[string]any", savedRec.Data)
	}
	nextCursor, _ := savedData["next_cursor"].(string)
	if running, _ := savedData["running"].(bool); !running || nextCursor == "" || nextCursor == "0" {
		t.Fatalf("expected running=true and advanced next_cursor in saved envelope, got %+v", savedData)
	}
	if !strings.Contains(string(liveSavedBytes), "gen1-live-chunk") {
		t.Fatalf("saved envelope missing gen1-live-chunk: %s", string(liveSavedBytes))
	}

	// 2. Overwrite the live generation file on disk AFTER the consuming read:
	// @scratch/live-capture.json MUST keep exact gen-1 bytes & digest!
	liveFilePath := filepath.Join(outputRoot, scratch.JobOutputsSubdir, handle, "output.txt")
	testutil.FailErr(t, "chmod live generation file for overwrite", os.Chmod(liveFilePath, 0o600))
	testutil.FailErr(t, "overwrite live generation file", os.WriteFile(liveFilePath, []byte("gen2-overwritten-on-disk\n"), 0o600))
	afterOverwriteBytes, err := os.ReadFile(filepath.Join(scratchRoot, "live-capture.json"))
	testutil.FailErr(t, "re-read live-capture.json after overwrite", err)
	if string(afterOverwriteBytes) != string(liveSavedBytes) || strings.Contains(string(afterOverwriteBytes), "gen2-overwritten-on-disk") {
		t.Fatalf("overwriting live generation altered saved scratch artifact: %s", string(afterOverwriteBytes))
	}
	liveSum := sha256.Sum256(liveSavedBytes)
	liveAssess, err := exportSvc.Inspect(metaRoot, scratchRoot, "sess-a8-live", "live-capture.json", true)
	testutil.FailErr(t, "Inspect live-capture.json", err)
	if !liveAssess.Found || liveAssess.Mutated || liveAssess.Record.SHA256 != hex.EncodeToString(liveSum[:]) || liveAssess.Record.Format != scratchexport.FormatJSON {
		t.Fatalf("unexpected live-capture.json metadata: %+v", liveAssess)
	}

	// 3. Release job so gen-2 streams, then read at nextCursor: proves real
	// cursor consumption advances to post-cursor bytes without repeating gen-1!
	releaseJob()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for background job completion after releasing gate")
	}
	var postRaw string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cCtx, cTC := makeCtx("inv-a8-live-2")
		raw, rErr := reg.Run(cCtx, recall.ToolName, map[string]any{
			"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": handle, "cursor": nextCursor}},
		}, cTC)
		testutil.FailErr(t, "recall job.output at nextCursor", rErr)
		if strings.Contains(raw, "gen2-after-cursor") {
			postRaw = raw
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if postRaw == "" || strings.Contains(postRaw, "gen1-live-chunk") {
		t.Fatalf("post-cursor job.output read did not advance cleanly past gen1: %s", postRaw)
	}
	if jobCalls.Load() < 2 {
		t.Fatalf("expected post-cursor read to invoke job.output after initial consuming save_as, got %d calls", jobCalls.Load())
	}
}

func TestA8InlineCaptureAndNoSaveParityWithAbsenceOfAutomaticCT05Output(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	scratchRoot := t.TempDir()
	outputRoot := t.TempDir()
	metaRoot := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "a8-inline.db"))
	testdbseed.InsertSession(t, sqlDB, "sess-a8-inline", testdbseed.DefaultProjectID)

	var inlineCalls atomic.Int32
	exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)

	reg := tools.NewDefaultRegistry()
	recallSvc := recall.NewService(sqlDB, "")
	recallSvc.SetRecordAuthorizer(TurnReachRecordAuthorizer(recallSvc.RecordRegistry()))
	recallSvc.SetRecordOperationGate(allowAllRecallGate)
	testutil.FailErr(t, "BindRecallDomainViews", BindRecallDomainViews(recallSvc, DomainViewBindings{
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
			Identity:   tools.InvocationIdentity{SessionID: "sess-a8-inline", ProjectID: testdbseed.DefaultProjectID, ToolCallID: invID},
			Effects:    tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
			Source:     tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
			Host: tools.InvocationHost{
				SessionScratchDir:           scratchRoot,
				SessionOutputDir:            outputRoot,
				SessionScratchExportMetaDir: metaRoot,
				ScratchExport:               exportSvc,
				AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
			},
			Turn: tools.InvocationTurn{
				TurnOfferedToolNames: offered,
				TurnToolPlan:         plan,
				RecallViewGrants:     map[string]bool{"source.history": true},
				TurnRootCount:        1,
				TurnRootCountKnown:   true,
			},
		}
		return toolreach.WithRequest(ctx, tools.TurnReach(tc)), tc
	}

	// 1. Omitted save_as: compact inline response returned directly, ZERO scratch
	// files created, ZERO automatic CT05 output files created, 1 producer call.
	noSaveCtx, noSaveTC := makeCtx("inv-a8-nosave")
	baselineRaw, err := reg.Run(noSaveCtx, recall.ToolName, map[string]any{
		"record": map[string]any{"view": "source.history", "params": map[string]any{"path": "main.go"}},
	}, noSaveTC)
	testutil.FailErr(t, "recall source.history without save_as", err)
	if !strings.Contains(baselineRaw, `"main.go"`) || strings.Contains(baselineRaw, `"saved"`) {
		t.Fatalf("no-save baseline response unexpected: %s", baselineRaw)
	}
	if inlineCalls.Load() != 1 {
		t.Fatalf("no-save inline producer calls = %d, want 1", inlineCalls.Load())
	}
	if scratchEntries, rErr := os.ReadDir(scratchRoot); rErr != nil || len(scratchEntries) != 0 {
		t.Fatalf("omitted save_as created unexpected scratch files: err=%v entries=%v", rErr, scratchEntries)
	}
	if outEntries, rErr := os.ReadDir(outputRoot); rErr != nil || len(outEntries) != 0 {
		t.Fatalf("compact inline result unexpectedly created automatic CT05 output files: err=%v entries=%v", rErr, outEntries)
	}

	// 2. Same producer & input WITH save_as: exports exact baseline bytes to
	// @scratch/inline-capture.json with verified digest & custody, still ZERO
	// automatic CT05 output files, and 1 additional producer call.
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
	if outEntries, rErr := os.ReadDir(outputRoot); rErr != nil || len(outEntries) != 0 {
		t.Fatalf("inline save_as unexpectedly created automatic CT05 output files: err=%v entries=%v", rErr, outEntries)
	}
	inlineSum := sha256.Sum256(inlineSavedBytes)
	inlineAssess, err := exportSvc.Inspect(metaRoot, scratchRoot, "sess-a8-inline", "inline-capture.json", true)
	testutil.FailErr(t, "Inspect inline-capture.json", err)
	if !inlineAssess.Found || inlineAssess.Mutated || inlineAssess.Record.SHA256 != hex.EncodeToString(inlineSum[:]) || inlineAssess.Record.Format != scratchexport.FormatJSON {
		t.Fatalf("unexpected inline-capture.json metadata: %+v", inlineAssess)
	}
}

type memRecallExportOutcomes struct {
	mu      sync.Mutex
	records map[string]scratchexport.ExportOutcome
}

func (m *memRecallExportOutcomes) RecordExportOutcome(_ context.Context, sessionID, invocationID string, outcome scratchexport.ExportOutcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records[sessionID+"\x00"+invocationID] = outcome
	return nil
}

func (m *memRecallExportOutcomes) LookupExportOutcome(_ context.Context, sessionID, invocationID string) (scratchexport.ExportOutcome, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[sessionID+"\x00"+invocationID]
	return rec, ok, nil
}

func TestRecallTerminalOutputSaveAsConsumesPTYCursorOnceAndReplays(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix openpty")
	}
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "recall-terminal-saveas.db")
	sessionID := "sess-pty-saveas"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)

	bg := newTestBackgroundRegistry(t)
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterTerminalSessionTools", RegisterTerminalSessionTools(reg, bg))

	workDir := t.TempDir()
	script := filepath.Join(workDir, "emit.sh")
	testutil.FailErr(t, "write pty script", os.WriteFile(script, []byte("#!/bin/sh\nprintf 'PTY-CHUNK-ONE\\n'\nIFS= read -r _\n"), 0o755))

	openCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: workDir, IsPrimary: true}}},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	openRaw, err := reg.Run(ctx, terminal.OpenToolName, map[string]any{
		"command": script,
		"winsize": map[string]any{"cols": 80.0, "rows": 24.0},
	}, openCtx)
	testutil.FailErr(t, "terminal_open", err)
	var opened terminal.OpenResult
	testutil.FailErr(t, "decode terminal_open", json.Unmarshal([]byte(openRaw), &opened))
	t.Cleanup(func() {
		_, _ = reg.Run(context.Background(), terminal.CloseToolName, map[string]any{"id": opened.ID}, openCtx)
	})

	realRead := terminal.ReadHandler(bg)
	var ptyReads atomic.Int32
	svc := recall.NewService(sqlDB, "")
	svc.SetRecordAuthorizer(TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })
	testutil.FailErr(t, "BindRecallDomainViews", BindRecallDomainViews(svc, DomainViewBindings{
		TerminalOutput: func(c context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
			ptyReads.Add(1)
			return realRead(c, a, tc)
		},
	}))
	testutil.FailErr(t, "RegisterRecallTool", RegisterRecallTool(reg, svc))

	scratchRoot := t.TempDir()
	metaRoot := t.TempDir()
	outcomes := &memRecallExportOutcomes{records: map[string]scratchexport.ExportOutcome{}}
	exportSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), outcomes)

	offered := []string{recall.ToolName}
	tctx := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-pty-saveas-1"},
		Identity:   tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-pty-1"},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchRoot,
			SessionScratchExportMetaDir: metaRoot,
			MaxToolSpillBytes:           1 << 20,
			ScratchExport:               exportSvc,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
		},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: offered,
			TurnToolPlan:         toolsurface.Compile(offered, nil),
			RecallViewGrants:     map[string]bool{"terminal.output": true},
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	callCtx := toolreach.WithRequest(ctx, tools.TurnReach(tctx))
	args := map[string]any{
		"record": map[string]any{
			"view":   "terminal.output",
			"params": map[string]any{"id": opened.ID, "idle_ms": 150.0, "timeout_ms": 2000.0},
		},
		"save_as": "pty-out.json",
	}

	raw, err := reg.Run(callCtx, recall.ToolName, args, tctx)
	testutil.FailErr(t, "initial terminal.output save_as", err)
	if ptyReads.Load() != 1 {
		t.Fatalf("expected 1 real terminal.ReadHandler call, got %d", ptyReads.Load())
	}
	savedBytes, err := os.ReadFile(filepath.Join(scratchRoot, "pty-out.json"))
	testutil.FailErr(t, "read saved pty-out.json", err)
	var saved recall.Result
	testutil.FailErr(t, "decode saved terminal.output", json.Unmarshal(savedBytes, &saved))
	data, _ := saved.Record.Data.(map[string]any)
	firstNext, _ := data["next_cursor"].(float64)
	if data["start_cursor"] != float64(0) || firstNext <= 0 || !strings.Contains(fmt.Sprint(data["text"]), "PTY-CHUNK-ONE") {
		t.Fatalf("unexpected initial PTY read payload: %+v", data)
	}

	// Replay on same invocation ID after removing working copy must NOT advance the real PTY cursor.
	testutil.FailErr(t, "remove working copy", os.Remove(filepath.Join(scratchRoot, "pty-out.json")))
	replayed, err := reg.Run(callCtx, recall.ToolName, args, tctx)
	testutil.FailErr(t, "replay terminal.output save_as", err)
	if replayed != raw || ptyReads.Load() != 1 {
		t.Fatalf("replay re-invoked terminal.ReadHandler: reads=%d replayed=%s", ptyReads.Load(), replayed)
	}

	// Verify the live PTY cursor sits at firstNext (did not advance on replay).
	probeRaw, err := realRead(ctx, map[string]any{"id": opened.ID, "idle_ms": 50.0, "timeout_ms": 200.0}, openCtx)
	testutil.FailErr(t, "probe real PTY cursor", err)
	var probe map[string]any
	testutil.FailErr(t, "decode PTY probe", json.Unmarshal([]byte(probeRaw), &probe))
	if probe["start_cursor"] != firstNext || probe["next_cursor"] != firstNext {
		t.Fatalf("real PTY cursor drifted across replay: want %v, got start=%v next=%v", firstNext, probe["start_cursor"], probe["next_cursor"])
	}
}

func TestRecallHitsSaveAsProducerTruncatedVsExportTruncated(t *testing.T) {
	ctx := t.Context()
	result := &recall.Result{
		Resolution:  recall.ResolutionMatched,
		ScopeStated: "session",
		QueryStated: "errors",
		Count:       recall.Count{Relation: recall.RelationAtLeast, Value: 3},
		Truncated:   true,
		Hits: []recall.Hit{
			{HitID: "h1", Handle: "read#1", Kind: "source_read", Tool: "read", Path: "a.go", Body: []string{strings.Repeat("a", 80)}},
			{HitID: "h2", Handle: "read#2", Kind: "source_read", Tool: "read", Path: "b.go", Body: []string{strings.Repeat("b", 80)}},
			{HitID: "h3", Handle: "read#3", Kind: "source_read", Tool: "read", Path: "c.go", Body: []string{strings.Repeat("c", 80)}},
		},
	}

	type savedEnv struct {
		Saved scratchexport.SavedSummary `json:"saved"`
	}
	run := func(name string, maxBytes int, invID, dest string) (scratchexport.SavedSummary, []byte) {
		t.Helper()
		scratchRoot := t.TempDir()
		metaRoot := t.TempDir()
		svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)
		tctx := tools.ToolContext{
			Invocation: tools.Invocation{ID: invID},
			Identity:   tools.InvocationIdentity{SessionID: "sess-trunc", MessageID: "msg-trunc", ToolCallID: invID},
			Host: tools.InvocationHost{
				SessionScratchDir:           scratchRoot,
				SessionScratchExportMetaDir: metaRoot,
				MaxToolSpillBytes:           maxBytes,
				ScratchExport:               svc,
				AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
			},
			Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		}
		raw, err := exportRecallResult(ctx, tctx, dest, result, 0)
		testutil.FailErr(t, name, err)
		var env savedEnv
		testutil.FailErr(t, name+" decode", json.Unmarshal([]byte(raw), &env))
		savedBytes, err := os.ReadFile(filepath.Join(scratchRoot, dest))
		testutil.FailErr(t, name+" read saved", err)
		return env.Saved, savedBytes
	}

	// 1. Producer-truncated only (fits within generous ceiling):
	// complete=false, producer_truncated=true, export_truncated=false.
	prodOnly, _ := run("producer-truncated-only", 1<<20, "inv-prod-only", "prod-only.json")
	if prodOnly.Complete || !prodOnly.ProducerTruncated || prodOnly.ExportTruncated {
		t.Fatalf("expected complete=false, producer_truncated=true, export_truncated=false; got %+v", prodOnly)
	}

	// 2. Both producer-truncated AND export-truncated (tight ceiling fits a strict prefix of hits):
	// complete=false, producer_truncated=true, export_truncated=true,
	// continuation.next_offset == len(decodedSavedHits) and saved hits match exact input prefix in order.
	both, bothBytes := run("producer-and-export-truncated", 620, "inv-both-trunc", "both-trunc.json")
	if both.Complete || !both.ProducerTruncated || !both.ExportTruncated {
		t.Fatalf("expected complete=false, producer_truncated=true, export_truncated=true; got %+v", both)
	}
	var savedDoc struct {
		Hits []recall.Hit `json:"hits"`
	}
	testutil.FailErr(t, "decode both-trunc.json", json.Unmarshal(bothBytes, &savedDoc))
	cont, _ := both.Continuation.(map[string]any)
	nextOff, _ := cont["next_offset"].(float64)
	if cont == nil || len(savedDoc.Hits) < 1 || len(savedDoc.Hits) >= len(result.Hits) || int(nextOff) != len(savedDoc.Hits) {
		t.Fatalf("expected continuation.next_offset == len(savedHits) in [1,%d), got next_offset=%v len=%d", len(result.Hits), nextOff, len(savedDoc.Hits))
	}
	for i, gotHit := range savedDoc.Hits {
		if gotHit.HitID != result.Hits[i].HitID {
			t.Fatalf("saved hit[%d].HitID = %q, want %q (exact input prefix order)", i, gotHit.HitID, result.Hits[i].HitID)
		}
	}
}
