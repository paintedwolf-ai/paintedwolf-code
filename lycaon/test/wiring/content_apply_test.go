package wiring

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func applyReviewedText(ctx context.Context, gate *toolhost.ContentApplyService, tool string, resolved projectpaths.Resolved, before *string, after string, tctx tools.ToolContext) (string, error) {
	review, err := gate.PrepareReview(ctx, tool, resolved, tctx)
	if err != nil {
		return "", err
	}
	if review == nil {
		return after, nil
	}
	return review.ApproveText(ctx, before, after, tctx)
}

func TestContentApplyDefaultOffParity(t *testing.T) {
	h := BuildForTest(t)
	review := mustReviewStore(t, h.ConfigRoot)
	ctx := context.Background()
	projectDir := t.TempDir()
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, projectDir)
	testutil.FailErr(t, "create test session", err)
	gate := &toolhost.ContentApplyService{
		Mgr:    h.Sessions.Checkpoints,
		Review: review,
	}
	after, err := applyReviewedText(ctx, gate, "write", projectpaths.Resolved{DisplayPath: "a.txt"}, nil, "hello", tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: projectDir, IsPrimary: true}},
			ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: sess.ID,
			ProjectID: testdbseed.DefaultProjectID},
	})
	if err != nil {
		testutil.FailErr(t, "content_apply gate should passthrough when review policy off", err)
	}
	if after != "hello" {
		t.Fatalf("after = %q want passthrough", after)
	}
}

func TestContentApplyEmittedWhenPolicyOn(t *testing.T) {
	h := BuildForTest(t)
	ctx := h.OwnerCtx(t, context.Background())
	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, settingsoverlay.DirName()), 0o755); err != nil {
		testutil.FailErr(t, "create project overlay directory", err)
	}
	reviewBody := "review_paths:\n  - path: '**'\n"
	if err := os.WriteFile(filepath.Join(projectDir, settingsoverlay.DirName(), "review.yaml"), []byte(reviewBody), 0o600); err != nil {
		testutil.FailErr(t, "write project review.yaml with a review_paths rule", err)
	}
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, projectDir)
	testutil.FailErr(t, "create test session", err)
	gate := &toolhost.ContentApplyService{
		Mgr:    h.Sessions.Checkpoints,
		Review: mustReviewStore(t, h.ConfigRoot),
	}
	done := make(chan error, 1)
	go func() {
		_, err := applyReviewedText(ctx, gate, "write", projectpaths.Resolved{DisplayPath: "review.txt"}, nil, "pending bytes", tools.ToolContext{
			Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: projectDir, IsPrimary: true}},
				ActiveRootID: "r1"},
			Identity: tools.InvocationIdentity{SessionID: sess.ID,
				ProjectID: testdbseed.DefaultProjectID},
		})
		done <- err
	}()
	checkpointID := WaitForCard(ctx, t, h, sess.ID, wire.CheckpointKindContentApply, done).ID
	if _, err := h.Sessions.Checkpoints.ResolveCheckpoint(ctx, sess.ID, checkpointID, wire.CheckpointKindContentApply, nil, &hitl.ContentApplyResolve{
		Decision: wire.ContentApplyApprove,
	}); err != nil {
		testutil.FailErr(t, "approve content_apply checkpoint", err)
	}
	if err := <-done; err != nil {
		testutil.FailErr(t, "content_apply gate should complete after checkpoint approval", err)
	}
}

func TestContentApplyAppliesWhenPathNotReviewed(t *testing.T) {
	h := BuildForTest(t)
	ctx := context.Background()
	projectDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projectDir, settingsoverlay.DirName()), 0o755); err != nil {
		testutil.FailErr(t, "create project overlay directory", err)
	}
	// Review is targeted: only src/** is reviewed, so a write to docs/ applies directly.
	reviewBody := "review_paths:\n  - path: 'src/**'\n"
	if err := os.WriteFile(filepath.Join(projectDir, settingsoverlay.DirName(), "review.yaml"), []byte(reviewBody), 0o600); err != nil {
		testutil.FailErr(t, "write project review.yaml with a review_paths rule", err)
	}
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, projectDir)
	testutil.FailErr(t, "create test session", err)
	gate := &toolhost.ContentApplyService{
		Mgr:    h.Sessions.Checkpoints,
		Review: mustReviewStore(t, h.ConfigRoot),
	}
	after, err := applyReviewedText(ctx, gate, "write", projectpaths.Resolved{DisplayPath: "docs/readme.md"}, nil, "instant", tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: projectDir, IsPrimary: true}},
			ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: sess.ID,
			ProjectID: testdbseed.DefaultProjectID},
	})
	if err != nil {
		testutil.FailErr(t, "content_apply gate should pass through a path outside review_paths", err)
	}
	if after != "instant" {
		t.Fatalf("after = %q want instant passthrough", after)
	}
	pending, err := h.Sessions.Checkpoints.ListPending(ctx, sess.ID, nil)
	testutil.FailErr(t, "list pending checkpoints", err)
	if len(pending) != 0 {
		t.Fatalf("expected no checkpoint for an unreviewed path, got %d pending: %+v", len(pending), pending)
	}
}

func TestContentApplyRejectStructuredError(t *testing.T) {
	h := BuildForTest(t)
	review := mustReviewStore(t, h.ConfigRoot)
	ctx := h.OwnerCtx(t, context.Background())
	projectDir := t.TempDir()
	if err := review.PutProject(projectDir, settings.ReviewConfig{ReviewPaths: []settings.ContentReviewRule{{Path: "**"}}}); err != nil {
		testutil.FailErr(t, "enable review policy on project", err)
	}
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, projectDir)
	testutil.FailErr(t, "create test session", err)
	gate := &toolhost.ContentApplyService{Mgr: h.Sessions.Checkpoints, Review: review}
	done := make(chan error, 1)
	go func() {
		_, err := applyReviewedText(ctx, gate, "write", projectpaths.Resolved{DisplayPath: "x.txt"}, nil, "nope", tools.ToolContext{
			Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: projectDir, IsPrimary: true}},
				ActiveRootID: "r1"},
			Identity: tools.InvocationIdentity{SessionID: sess.ID,
				ProjectID: testdbseed.DefaultProjectID},
		})
		done <- err
	}()
	checkpointID := WaitForCard(ctx, t, h, sess.ID, wire.CheckpointKindContentApply, done).ID
	if _, err := h.Sessions.Checkpoints.ResolveCheckpoint(ctx, sess.ID, checkpointID, wire.CheckpointKindContentApply, nil, &hitl.ContentApplyResolve{
		Decision: wire.ContentApplyReject,
		Guidance: "shorten the timeout instead",
	}); err != nil {
		testutil.FailErr(t, "reject content_apply checkpoint", err)
	}
	gateErr := <-done
	reject := toolrejection.AsToolReject(gateErr)
	if reject == nil {
		t.Fatalf("err = %v want structured ToolReject", gateErr)
	}
	if reject.Code != policycode.ContentApplyRejected {
		t.Fatalf("code = %q want CONTENT_APPLY_REJECTED", reject.Code)
	}
	if got := reject.Data["user_guidance"]; got != "shorten the timeout instead" {
		t.Fatalf("user_guidance = %v want composer direction", got)
	}
}

// A path rule without a tool holds every change that a tool brings to the gate,
// and leaves a change that keeps the text as it is without a card.
func TestContentApplyHoldsEveryChangeOfText(t *testing.T) {
	for _, tool := range []string{toolcontract.ToolWrite, toolcontract.ToolRestoreVersion} {
		t.Run(tool, func(t *testing.T) {
			h := BuildForTest(t)
			ctx := h.OwnerCtx(t, context.Background())
			projectDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(projectDir, settingsoverlay.DirName()), 0o755); err != nil {
				testutil.FailErr(t, "create project overlay directory", err)
			}
			reviewBody := "review_paths:\n  - path: '**'\n"
			if err := os.WriteFile(filepath.Join(projectDir, settingsoverlay.DirName(), "review.yaml"),
				[]byte(reviewBody), 0o600); err != nil {
				testutil.FailErr(t, "write project review.yaml", err)
			}
			sess, err := h.CreateHarnessSession(t,
				wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, projectDir)
			testutil.FailErr(t, "create test session", err)
			gate := &toolhost.ContentApplyService{
				Mgr:    h.Sessions.Checkpoints,
				Review: mustReviewStore(t, h.ConfigRoot),
			}

			before, place := "present\n", projectpaths.Resolved{DisplayPath: "reviewed.txt"}
			call := tools.ToolContext{
				Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: projectDir, IsPrimary: true}},
					ActiveRootID: "r1"},
				Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID},
			}
			same := make(chan error, 1)
			go func() {
				after, err := applyReviewedText(ctx, gate, tool, place, &before, before, call)
				if err == nil && after != before {
					err = fmt.Errorf("unchanged text became %q", after)
				}
				same <- err
			}()
			testutil.WaitFor(t, "the unchanged text passes the gate", func() bool {
				pending, err := h.Sessions.Checkpoints.ListPending(ctx, sess.ID, nil)
				testutil.FailErr(t, "list pending cards", err)
				if len(pending) != 0 {
					t.Fatalf("unchanged text waits for a card: %+v", pending[0].ContentApply)
				}
				return len(same) == 1
			})
			testutil.FailErr(t, "pass unchanged text", <-same)

			done := make(chan error, 1)
			go func() {
				_, err := applyReviewedText(ctx, gate, tool, place, &before, "changed\n", call)
				done <- err
			}()

			checkpointID := WaitForCard(ctx, t, h, sess.ID, wire.CheckpointKindContentApply, done).ID
			if _, err := h.Sessions.Checkpoints.ResolveCheckpoint(ctx, sess.ID, checkpointID,
				wire.CheckpointKindContentApply, nil, &hitl.ContentApplyResolve{
					Decision: wire.ContentApplyApprove,
				}); err != nil {
				testutil.FailErr(t, "approve content_apply checkpoint", err)
			}
			if err := <-done; err != nil {
				testutil.FailErr(t, "gate should complete after approval", err)
			}
		})
	}
}

func mustReviewStore(t *testing.T, configRoot string) *settings.ReviewStore {
	t.Helper()
	review, err := settings.NewReviewStoreAt(filepath.Join(configRoot, "review.yaml"))
	testutil.FailErr(t, "open review settings store", err)
	return review
}
