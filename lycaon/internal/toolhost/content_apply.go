package toolhost

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkflowReviewSource returns the review a session's workflow has in force and
// the name of that workflow, or nil when no workflow states one.
type WorkflowReviewSource interface {
	ContentReview(ctx context.Context, sessionID string) (string, *workflowdef.PhaseContentReview, error)
}

// ContentApplyService gates filesystem writes behind content_apply checkpoints.
type ContentApplyService struct {
	Mgr      hitl.CheckpointManager
	Review   *settings.ReviewStore
	Workflow WorkflowReviewSource
}

// ReviewNeed reports whether a person reviews a change. Workflow names the
// workflow that asks; it is empty when a review rule does.
type ReviewNeed struct {
	Required bool
	Workflow string
}

// RequiresReview reports whether tool/path needs content_apply under merged
// policy. An error means the policy is unknown, so the change must not land.
func (s *ContentApplyService) RequiresReview(ctx context.Context, sessionID, projectDir, tool, path string) (ReviewNeed, error) {
	if s == nil || s.Mgr == nil || s.Review == nil {
		return ReviewNeed{}, nil
	}
	cfg := s.Review.Get(llm.SettingsScopeProject, projectDir)
	if toolcontract.MutatesContent(tool) && cfg.MatchesReviewPath(tool, path) {
		return ReviewNeed{Required: true}, nil
	}
	if s.Workflow == nil {
		return ReviewNeed{}, nil
	}
	name, review, err := s.Workflow.ContentReview(ctx, sessionID)
	if err != nil {
		return ReviewNeed{}, fmt.Errorf("read the workflow's review policy: %w", err)
	}
	if !workflowRequiresReview(review, tool, path) {
		return ReviewNeed{}, nil
	}
	return ReviewNeed{Required: true, Workflow: name}, nil
}

func stringOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func workflowRequiresReview(review *workflowdef.PhaseContentReview, tool, path string) bool {
	if review == nil || review.None {
		return false
	}
	if len(review.Tools) > 0 {
		match := false
		for _, t := range review.Tools {
			if t == tool {
				match = true
				break
			}
		}
		if !match {
			return false
		}
	}
	if len(review.Paths) > 0 {
		for _, p := range review.Paths {
			if reviewGlobMatch(p, path) {
				return true
			}
		}
		return false
	}
	return true
}

func reviewGlobMatch(pattern, path string) bool {
	pattern = strings.TrimSpace(pattern)
	path = strings.TrimSpace(path)
	if pattern == "" || pattern == "**" || pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "/**")
		return path == prefix || strings.HasPrefix(path, prefix+"/")
	}
	return pattern == path
}

// GateApply blocks until the user resolves content_apply, then returns the one
// host-composed byte sequence the native tool may write.
func (s *ContentApplyService) GateApply(ctx context.Context, tool, path string, before *string, after string, tctx tools.ToolContext) (string, error) {
	need, err := s.RequiresReview(ctx, tctx.Identity.SessionID, tctx.ActiveRootPath(), tool, path)
	if err != nil {
		return "", err
	}
	if !need.Required {
		return after, nil
	}
	// The invocation's content decisions key on the resolved destination.
	reviewedPath := ""
	if resolved, err := projectpaths.ResolveWrite(ctx, nil, tctx, path); err == nil {
		reviewedPath = resolved.Abs
	} else if tctx.Files.FileChangeReview != nil {
		return "", err
	}
	// The person reviews the change with managed values echoed as their
	// references; that same text keys the decision and the gate coverage.
	maskedAfter := tctx.Effects.Secrets.ReferenceEchoes(after)
	var maskedBefore *string
	if before != nil {
		mb := tctx.Effects.Secrets.ReferenceEchoes(*before)
		maskedBefore = &mb
	}
	if reviewedPath != "" {
		if final, ok := tctx.ContentDecision(reviewedPath, stringOrEmpty(maskedBefore), maskedAfter); ok {
			return tctx.Effects.Secrets.Substitute(final)
		}
	}

	payload := &hitl.ContentApplyPayload{
		Tool:       tool,
		ToolCallID: tctx.Identity.ToolCallID,
		Path:       path,
		Before:     maskedBefore,
		After:      maskedAfter,
		Workflow:   need.Workflow,
	}
	resp, err := s.Mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID:    tctx.Identity.SessionID,
		Kind:         api.CheckpointKindContentApply,
		Title:        fmt.Sprintf("Review edit: %s", path),
		ProjectID:    tctx.Identity.ProjectID,
		ContentApply: payload,
	})
	if err != nil {
		return "", err
	}
	release := tools.HoldForApproval(tctx.Effects.Presence, resp.CheckpointID)
	final, err := hitl.WaitForCheckpoint(ctx, s.Mgr, resp.CheckpointID)
	release()
	if err != nil {
		return "", err
	}
	if final.ContentResult == nil {
		switch final.Status {
		case hitl.DecisionStatusExpired:
			return "", fmt.Errorf("%s", hitl.ErrContentApplyExpired)
		case hitl.DecisionStatusCanceled:
			return "", context.Canceled
		default:
			return "", fmt.Errorf("%s", hitl.ErrContentApplyUnresolved)
		}
	}
	switch final.ContentResult.Decision {
	case api.ContentApplyReject:
		reject := &toolrejection.ToolReject{
			Code: policycode.ContentApplyRejected,
			Data: map[string]any{"path": filepath.ToSlash(strings.TrimSpace(path))},
		}
		toolrejection.AttachUserGuidance(reject, final.ContentResult.Guidance)
		return "", reject
	case api.ContentApplyApprove, api.ContentApplyApprovePartial:
		if reviewedPath != "" {
			tctx.RecordContentApproval(reviewedPath, stringOrEmpty(maskedBefore), maskedAfter, final.ContentResult.FinalAfter)
		}
		return tctx.Effects.Secrets.Substitute(final.ContentResult.FinalAfter)
	default:
		return "", fmt.Errorf("%s", hitl.ErrContentApplyUnresolved)
	}
}
