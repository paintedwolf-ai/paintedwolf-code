//go:build darwin || linux

package native

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func touchCatalogSpec(t *testing.T) toolcontract.CommandSpecification {
	t.Helper()
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	for _, spec := range catalog.Commands {
		if spec.Name == "touch" {
			return spec
		}
	}
	t.Fatal("touch not found in command catalog")
	return toolcontract.CommandSpecification{}
}

// TestRenameListsOnlyDestinationInChangedFiles verifies that renameAgentEntry
// records only the destination in ChangedFiles while FromAbsPath keeps its
// existing SourceContext recording.
func TestRenameListsOnlyDestinationInChangedFiles(t *testing.T) {
	ctx := t.Context()
	_, tctx, inside, _ := outsideNativeFixture(t)

	src := filepath.Join(inside, "old.txt")
	dst := filepath.Join(inside, "new.txt")
	testutil.FailErr(t, "seed source", os.WriteFile(src, []byte("hello\n"), 0o644))

	tctx.Effects.Out = &tools.ToolInvocationOut{}
	testutil.FailErr(t, "rename file", renameAgentEntry(ctx, tctx, testMutationTarget(src), testMutationTarget(dst), 0, nil, nil))

	if !slices.Equal(tctx.Effects.Out.ChangedFiles.Paths, []string{dst}) {
		t.Fatalf("ChangedFiles.Paths = %v, want destination only [%s]", tctx.Effects.Out.ChangedFiles.Paths, dst)
	}
	if tctx.Effects.Out.SourceContext == nil {
		t.Fatal("expected SourceContext to be populated for rename")
	}
	var paths []string
	for _, loc := range tctx.Effects.Out.SourceContext.Locations {
		paths = append(paths, loc.Path)
	}
	if !slices.Contains(paths, "new.txt") || !slices.Contains(paths, "old.txt") {
		t.Fatalf("rename SourceContext paths = %v, want both new.txt and old.txt", paths)
	}
}

// TestRealScratchCommandDeliveryFittingTrimmingAndMetadataRoundTrip exercises
// Card 01 + Card 02 end to end with zero hand-built ProgramOutcome JSON and
// zero injected SourceContext locations:
//  1. Real ProgramRuntime command execution calling applyAgentFile to write
//     docker-compose.yml, prometheus/prometheus.yml, and dashboard.json into
//     the chat's scratch folder, recording real host FileIDs and producing
//     real $scratch/... entries in ProgramOutcome.ChangedFiles.
//  2. Production transcript.ProjectFor(AudiencePublisher, ...).
//  3. Production context-budget fitting (compaction.DeterministicFitWithReserve)
//     over the same conversation: generous budget keeps the tool result; tight
//     budget trims the tool result out.
//  4. CaptureSourceRequest.WithSessionAreas -> ForCompletion ->
//     sourceref.MentionedWithAreas -> BuildProjectPathReferences(BuildOptions)
//     for bare name, absolute host path, $scratch/..., and legacy @scratch/...
//  5. Stored metadata persistence round-trip (sourceref.EncodeMetadata ->
//     sourceref.DecodeMetadata).
func newRealScratchCommandFixture(
	t *testing.T,
	ledgerTC tools.ToolContext,
	scratchAbs, composePath, promPath, dashPath string,
) (*programtest.Fixture, func() *tools.ToolInvocationOut) {
	t.Helper()
	approved := []pathgrant.Path{
		{Path: fspath.CanonicalPath(composePath), Access: pathgrant.AccessWrite},
		{Path: fspath.CanonicalPath(promPath), Access: pathgrant.AccessWrite},
		{Path: fspath.CanonicalPath(dashPath), Access: pathgrant.AccessWrite},
	}
	touchSpec := touchCatalogSpec(t)
	var capturedOut *tools.ToolInvocationOut
	f := programtest.New(t, programtest.Options{
		Natives: func(string) map[string]command.NativeOperation {
			return map[string]command.NativeOperation{
				"touch": {
					Tool: "write",
					Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
						bound, err := commandprogram.CatalogBinder{}.Bind(touchSpec, req.Argv)
						if err != nil {
							return command.NativePrepared{}, err
						}
						return command.NativePrepared{
							Review: bound.Review("write"),
							Invoke: func(ctx context.Context, tc tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
								if err := applyAgentFile(ctx, tc, testMutationTarget(composePath), []byte("services: {}\n"), nil, ""); err != nil {
									return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectAttempted}, err
								}
								if err := applyAgentFile(ctx, tc, testMutationTarget(promPath), []byte("global: {}\n"), nil, ""); err != nil {
									return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectCompleted}, err
								}
								if err := applyAgentFile(ctx, tc, testMutationTarget(dashPath), []byte("{}\n"), nil, ""); err != nil {
									return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectCompleted}, err
								}
								return toolcontract.ProducerResult{
									Terminal:            toolcontract.ProducerCompleted,
									Complete:            true,
									PublicationEligible: true,
									EffectCertainty:     toolcontract.EffectCompleted,
								}, nil
							},
						}, nil
					},
				},
			}
		},
	})
	f.Configure = func(tc *tools.ToolContext) {
		tc.Identity.ProjectID = ledgerTC.Identity.ProjectID
		tc.Source = ledgerTC.Source
		tc.Host.SessionScratchDir = scratchAbs
		tc.Files.ApprovedFileAccess = approved
		capturedOut = &tools.ToolInvocationOut{}
		tc.Effects.Out = capturedOut
	}
	return f, func() *tools.ToolInvocationOut { return capturedOut }
}

func fitAndResolveScratchReply(
	projected []api.Message,
	proj *project.Project,
	areas projectroot.SessionAreas,
	maxTokens int,
	reply string,
) ([]api.Message, *api.SourceContext, []api.NavigationReference) {
	ctxMsgs := make([]compaction.ContextMessage, len(projected))
	for i, m := range projected {
		ctxMsgs[i] = compaction.ContextMessageFromAPI(m)
	}
	cfg := compaction.CompactionConfig{KeepRecentMessages: 1}
	fittedCtx := compaction.DeterministicFitWithReserve(cfg, ctxMsgs, maxTokens, 0)
	fittedAPI := compaction.ContextMessagesToAPI(fittedCtx, projected)

	req, capture := modelcall.CaptureSourceRequest(modelcall.CompletionRequest{Messages: fittedAPI})
	capture.WithSessionAreas(areas, nil)
	req.CaptureSources()
	completionCtx := capture.ForCompletion(&modelcall.Completion{Content: reply})
	replyCtx := sourceref.MentionedWithAreas(completionCtx, reply, areas)
	refs := navigationref.BuildProjectPathReferences(proj, reply, replyCtx, "r1", navigationref.BuildOptions{SessionAreas: areas})
	return fittedAPI, replyCtx, refs
}

func TestRealScratchCommandDeliveryFittingTrimmingAndMetadataRoundTrip(t *testing.T) {
	ctx := t.Context()
	_, ledgerTC, inside, outside := outsideNativeFixture(t)
	scratchAbs := fspath.CanonicalPath(outside)
	areas := projectroot.SessionAreas{Scratch: scratchAbs}

	testutil.FailErr(t, "create prometheus dir", os.MkdirAll(filepath.Join(outside, "prometheus"), 0o700))

	composePath := filepath.Join(outside, "docker-compose.yml")
	promPath := filepath.Join(outside, "prometheus", "prometheus.yml")
	dashPath := filepath.Join(outside, "dashboard.json")
	f, getCapturedOut := newRealScratchCommandFixture(t, ledgerTC, scratchAbs, composePath, promPath, dashPath)

	rawOutcome, err := f.Call(t, ctx, "touch docker-compose.yml")
	testutil.FailErr(t, "execute real command program", err)

	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode real ProgramOutcome", json.Unmarshal([]byte(rawOutcome), &outcome))
	wantCanonical := []string{
		"$scratch/docker-compose.yml",
		"$scratch/prometheus/prometheus.yml",
		"$scratch/dashboard.json",
	}
	if !slices.Equal(outcome.ChangedFiles, wantCanonical) {
		t.Fatalf("real ProgramOutcome.ChangedFiles = %v, want %v", outcome.ChangedFiles, wantCanonical)
	}
	if outcome.OmittedChangedFiles != 0 || outcome.ChangedFilesTruncated || outcome.ChangedFilesPath != "" {
		t.Fatalf("unexpected overflow fields on 3-file outcome: %+v", outcome)
	}
	capturedOut := getCapturedOut()
	if capturedOut == nil || capturedOut.SourceContext == nil || len(capturedOut.SourceContext.Locations) != 3 {
		t.Fatalf("expected 3 host-recorded outside locations, got %+v", capturedOut)
	}

	fileIDByBase := map[string]string{}
	for _, loc := range capturedOut.SourceContext.Locations {
		if loc.FileID == "" || loc.RootID != ledgerTC.Source.OutsideRoot.ID {
			t.Fatalf("host-recorded location missing FileID or outside root: %+v", loc)
		}
		fileIDByBase[filepath.Base(loc.Path)] = loc.FileID
	}

	status := outcome.Status
	toolMsg := api.Message{
		ID:            "msg-tool-real",
		Role:          api.MessageRoleTool,
		Origin:        api.MessageOriginTool,
		Authority:     api.ContentAuthorityNone,
		TrustTier:     api.ContentTrustTierUntrusted,
		Content:       rawOutcome,
		SourceContext: capturedOut.SourceContext,
		ToolResult: &api.ToolResult{
			Tool:       "command",
			ToolCallID: "call-real",
			Content:    rawOutcome,
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{ID: "inv-real", Tool: "command", ToolCallID: "call-real", Invoked: true},
			CommandProgram: &api.CommandProgramReceipt{
				ID:              outcome.ProgramID,
				ParentReceiptID: "inv-real",
				State:           outcome.State,
				StatusCode:      &status,
			},
		},
	}

	// Build one realistic conversation that starts WITH toolMsg and includes later
	// turns so compaction.DeterministicFitWithReserve drops toolMsg under a tight
	// budget while retaining it under a generous budget.
	conversation := []api.Message{
		{ID: "m-1", Role: api.MessageRoleUser, Content: "Create the monitoring files in scratch."},
		{ID: "m-2", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call-real", Name: "command", Args: map[string]any{"command": "touch docker-compose.yml"}}}},
		toolMsg,
		{ID: "m-3", Role: api.MessageRoleAssistant, Content: strings.Repeat("status update ", 40)},
		{ID: "m-4", Role: api.MessageRoleUser, Content: "Summarize the files you created."},
	}
	projected := transcript.ProjectFor(transcript.AudiencePublisher, conversation)

	proj := &project.Project{
		ID:      ledgerTC.Identity.ProjectID,
		Roots:   []project.Root{{ID: "r1", Label: "project", Path: inside, IsPrimary: true}},
		Outside: project.Root{ID: ledgerTC.Source.OutsideRoot.ID},
	}

	absProm := filepath.Join(scratchAbs, "prometheus", "prometheus.yml")
	replyCurrent := "Created `docker-compose.yml`, `" + absProm + "`, and `$scratch/dashboard.json`."
	replyLegacy := "Updated `@scratch/dashboard.json`."

	// Generous budget retains toolMsg -> all current spellings resolve to host FileIDs.
	fittedFull, replyCtx, refs := fitAndResolveScratchReply(projected, proj, areas, 64000, replyCurrent)
	if len(replyCtx.Locations) != 3 {
		t.Fatalf("generous budget replyCtx.Locations = %d, want 3 (fitted msgs=%d)", len(replyCtx.Locations), len(fittedFull))
	}
	if len(refs) != 3 {
		t.Fatalf("generous budget refs = %+v, want 3 resolved refs", refs)
	}
	wantByMention := map[string]string{
		"docker-compose.yml":      fileIDByBase["docker-compose.yml"],
		absProm:                   fileIDByBase["prometheus.yml"],
		"$scratch/dashboard.json": fileIDByBase["dashboard.json"],
	}
	for _, ref := range refs {
		wantID := wantByMention[ref.Mention]
		if ref.Status != api.NavigationResolved || ref.FileID != wantID || ref.RootID != ledgerTC.Source.OutsideRoot.ID {
			t.Fatalf("ref[%s] = %+v, want resolved with host FileID %s", ref.Mention, ref, wantID)
		}
	}

	// Stored metadata round-trip (EncodeMetadata -> DecodeMetadata).
	encodedMeta, err := sourceref.EncodeMetadata(refs, replyCtx)
	testutil.FailErr(t, "encode reply navigation metadata", err)
	decodedMeta, err := sourceref.DecodeMetadata(encodedMeta)
	testutil.FailErr(t, "decode reply navigation metadata", err)
	if len(decodedMeta.Refs) != 3 || len(decodedMeta.Context.Locations) != 3 {
		t.Fatalf("decoded metadata lost refs or context: %+v", decodedMeta)
	}
	for _, ref := range decodedMeta.Refs {
		if ref.FileID != wantByMention[ref.Mention] || ref.Status != api.NavigationResolved {
			t.Fatalf("decoded ref mismatch: %+v", ref)
		}
	}

	// Legacy @scratch spelling in a separate reply resolves to the exact same host FileID.
	_, legacyCtx, legacyRefs := fitAndResolveScratchReply(projected, proj, areas, 64000, replyLegacy)
	if len(legacyCtx.Locations) != 1 || legacyCtx.Locations[0].FileID != fileIDByBase["dashboard.json"] {
		t.Fatalf("legacyCtx = %+v, want dashboard.json FileID %s", legacyCtx, fileIDByBase["dashboard.json"])
	}
	if len(legacyRefs) != 1 || legacyRefs[0].Status != api.NavigationResolved || legacyRefs[0].FileID != fileIDByBase["dashboard.json"] {
		t.Fatalf("legacyRefs = %+v, want 1 resolved ref with FileID %s", legacyRefs, fileIDByBase["dashboard.json"])
	}

	// Real budget-driven trimming control: tight budget drops toolMsg from the SAME
	// conversation -> reply keeps 0 locations and 0 references for both spellings.
	for _, reply := range []string{replyCurrent, replyLegacy} {
		fittedTrimmed, trimCtx, trimRefs := fitAndResolveScratchReply(projected, proj, areas, 80, reply)
		for _, m := range fittedTrimmed {
			if m.ID == toolMsg.ID {
				t.Fatalf("tight budget did not trim tool message out: %+v", fittedTrimmed)
			}
		}
		if len(trimCtx.Locations) != 0 || len(trimRefs) != 0 {
			t.Fatalf("trimmed conversation for %q retained locations=%+v refs=%+v", reply, trimCtx, trimRefs)
		}
	}
}
