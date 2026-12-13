//go:build darwin || linux

package native

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// TestRealOutsideWriteReachesReplyWithHostRecordedFileID traces an actual
// applyAgentFile write through host-recorded FileID, settled command receipt,
// production request fitting (transcript.ProjectFor), CaptureSourceRequest ->
// ForCompletion, sourceref.Mentioned, and BuildProjectPathReferences WITHOUT
// injecting any SourceContext location.
func TestRealOutsideWriteReachesReplyWithHostRecordedFileID(t *testing.T) {
	ctx := t.Context()
	_, tctx, inside, outside := outsideNativeFixture(t)

	targetPath := filepath.Join(outside, "docker-compose.yml")
	tctx.Files.ApprovedFileAccess = []pathgrant.Path{{Path: fspath.CanonicalPath(targetPath), Access: pathgrant.AccessWrite}}
	tctx.Effects.Out = &tools.ToolInvocationOut{}

	// Real write through the host write door: records SourceContext (with host FileID) and ChangedFiles.
	testutil.FailErr(t, "real outside write", applyAgentFile(ctx, tctx, testMutationTarget(targetPath), []byte("services: {}\n"), nil, ""))

	if tctx.Effects.Out.SourceContext == nil || len(tctx.Effects.Out.SourceContext.Locations) != 1 {
		t.Fatalf("host did not record outside SourceContext: %+v", tctx.Effects.Out.SourceContext)
	}
	recordedLoc := tctx.Effects.Out.SourceContext.Locations[0]
	if recordedLoc.FileID == "" || recordedLoc.RootID != tctx.Source.OutsideRoot.ID {
		t.Fatalf("recorded location missing host FileID or outside root: %+v", recordedLoc)
	}
	if !slices.Equal(tctx.Effects.Out.ChangedFiles, []string{targetPath}) {
		t.Fatalf("ChangedFiles = %v, want [%s]", tctx.Effects.Out.ChangedFiles, targetPath)
	}

	// Build settled command receipt carrying the host-recorded ChangedFiles.
	status := 0
	outcome := command.ProgramOutcome{
		ProgramID:        "prog-real-write",
		DetailRef:        "output:program-source:prog-real-write",
		State:            "completed",
		Status:           status,
		ExecutedChildren: 1,
		CompletedEffects: 1,
		ChangedFiles:     []string{fspath.CanonicalPath(targetPath)},
	}
	rawOutcome, err := literaljson.Marshal(outcome)
	testutil.FailErr(t, "marshal real outcome", err)

	toolMsg := api.Message{
		ID:            "msg-real-write",
		Role:          api.MessageRoleTool,
		Origin:        api.MessageOriginTool,
		Authority:     api.ContentAuthorityNone,
		TrustTier:     api.ContentTrustTierUntrusted,
		Content:       string(rawOutcome),
		SourceContext: tctx.Effects.Out.SourceContext,
		ToolResult: &api.ToolResult{
			Tool:       "command",
			ToolCallID: "call-real-write",
			Content:    string(rawOutcome),
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{ID: "inv-real-write", Tool: "command", ToolCallID: "call-real-write", Invoked: true},
			CommandProgram: &api.CommandProgramReceipt{
				ID:              outcome.ProgramID,
				ParentReceiptID: "inv-real-write",
				State:           outcome.State,
				StatusCode:      &status,
			},
		},
	}

	proj := &project.Project{
		ID:      tctx.Identity.ProjectID,
		Roots:   []project.Root{{ID: "r1", Label: "project", Path: inside, IsPrimary: true}},
		Outside: project.Root{ID: tctx.Source.OutsideRoot.ID},
	}

	reply := "I created `docker-compose.yml` and `" + fspath.CanonicalPath(targetPath) + "`."

	// Production request fitting -> CaptureSourceRequest -> ForCompletion -> Mentioned -> BuildProjectPathReferences.
	projected := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{toolMsg})
	req, capture := modelcall.CaptureSourceRequest(modelcall.CompletionRequest{Messages: projected})
	req.CaptureSources()
	completionCtx := capture.ForCompletion(&modelcall.Completion{Content: reply})
	replyCtx := sourceref.Mentioned(completionCtx, reply)
	refs := navigationref.BuildProjectPathReferences(proj, reply, replyCtx, "r1")

	if len(replyCtx.Locations) != 1 || replyCtx.Locations[0].FileID != recordedLoc.FileID {
		t.Fatalf("reply SourceContext = %+v, want host FileID %s", replyCtx, recordedLoc.FileID)
	}
	if len(refs) != 2 {
		t.Fatalf("refs = %+v, want 2 resolved refs (bare name + absolute path)", refs)
	}
	for _, ref := range refs {
		if ref.Status != api.NavigationResolved || ref.FileID != recordedLoc.FileID || ref.RootID != tctx.Source.OutsideRoot.ID {
			t.Fatalf("ref = %+v, want resolved with host FileID %s", ref, recordedLoc.FileID)
		}
	}

	// Trimmed control: fitted request drops the tool result -> reply retains no location.
	trimmedProjected := transcript.ProjectFor(transcript.AudiencePublisher, []api.Message{
		{ID: "msg-user", Role: api.MessageRoleUser, Content: "What did you create?"},
	})
	trimReq, trimCapture := modelcall.CaptureSourceRequest(modelcall.CompletionRequest{Messages: trimmedProjected})
	trimReq.CaptureSources()
	trimCtx := sourceref.Mentioned(trimCapture.ForCompletion(&modelcall.Completion{Content: reply}), reply)
	if len(trimCtx.Locations) != 0 {
		t.Fatalf("trimmed request retained locations: %+v", trimCtx)
	}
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

	if !slices.Equal(tctx.Effects.Out.ChangedFiles, []string{dst}) {
		t.Fatalf("ChangedFiles = %v, want destination only [%s]", tctx.Effects.Out.ChangedFiles, dst)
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
