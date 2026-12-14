package wiring

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestContentApplyPartialReturnsOneHostComposedResult(t *testing.T) {
	h := BuildForTest(t)
	baseCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	ctx := h.OwnerCtx(t, baseCtx)
	projectDir := t.TempDir()
	review := mustReviewStore(t, h.ConfigRoot)
	testutil.FailErr(t, "enable review policy", review.PutProject(projectDir, settings.ReviewConfig{
		ReviewPaths: []settings.ContentReviewRule{{Path: "**"}},
	}))
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, projectDir)
	testutil.FailErr(t, "create test session", err)
	gate := &toolhost.ContentApplyService{Mgr: h.Sessions.Checkpoints, Review: review}
	before := "one\nkeep a\nkeep b\nthree\n"
	type gateResult struct {
		content string
		err     error
	}
	done := make(chan gateResult, 1)
	go func() {
		content, gateErr := gate.GateApply(ctx, "write", "notes.txt", &before, "ONE\nkeep a\nkeep b\nTHREE\n", tools.ToolContext{
			Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: projectDir, IsPrimary: true}},
				ActiveRootID: "r1"},
			Identity: tools.InvocationIdentity{SessionID: sess.ID,
				ProjectID: testdbseed.DefaultProjectID},
		})
		done <- gateResult{content: content, err: gateErr}
	}()

	var checkpointID, selectedHunk string
	testutil.WaitFor(t, "the content apply card is pending", func() bool {
		select {
		case res := <-done:
			testutil.FailErr(t, "content_apply gate returned early with error", res.err)
			t.Fatalf("GateApply returned early without raising a content_apply checkpoint (content=%q)", res.content)
		default:
		}
		allPending, listErr := h.Sessions.Checkpoints.ListPending(ctx, sess.ID, nil)
		testutil.FailErr(t, "list pending checkpoints", listErr)
		if len(allPending) == 0 {
			return false
		}
		if len(allPending) != 1 || allPending[0].Kind != wire.CheckpointKindContentApply {
			t.Fatalf("expected exactly 1 content_apply checkpoint, got %d: %+v", len(allPending), allPending)
		}
		if allPending[0].ContentApply == nil || len(allPending[0].ContentApply.Hunks) != 2 {
			t.Fatalf("content_apply checkpoint missing expected 2 hunks: %+v", allPending[0].ContentApply)
		}
		wantAfter := "ONE\nkeep a\nkeep b\nTHREE\n"
		if allPending[0].ContentApply.Tool != "write" || allPending[0].ContentApply.Path != "notes.txt" || allPending[0].ContentApply.After != wantAfter {
			t.Fatalf("content_apply payload = (tool=%q path=%q after=%q), want (write, notes.txt, %q)",
				allPending[0].ContentApply.Tool, allPending[0].ContentApply.Path, allPending[0].ContentApply.After, wantAfter)
		}
		checkpointID = allPending[0].ID
		selectedHunk = allPending[0].ContentApply.Hunks[1].ID
		return true
	})
	_, err = h.Sessions.Checkpoints.ResolveCheckpoint(ctx, sess.ID, checkpointID, wire.CheckpointKindContentApply, nil, &hitl.ContentApplyResolve{
		Decision: wire.ContentApplyApprovePartial, ApprovedHunks: []string{selectedHunk},
	})
	testutil.FailErr(t, "approve selected host hunk", err)
	var result gateResult
	select {
	case result = <-done:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for GateApply completion after partial approval: %v", ctx.Err())
	}
	testutil.FailErr(t, "content_apply gate", result.err)
	if want := "one\nkeep a\nkeep b\nTHREE\n"; result.content != want {
		t.Fatalf("composed content = %q, want %q", result.content, want)
	}
}
