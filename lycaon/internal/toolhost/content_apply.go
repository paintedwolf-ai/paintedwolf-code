package toolhost

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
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
// workflow that asks, when one does.
type ReviewNeed struct {
	Required bool
	Workflow string
}

// RequiresReview reports whether this change pauses for a person: because the
// workflow in force asks, or because a review rule of the project or device
// does. A workflow's review that cannot be read refuses the change, because a
// person cannot answer for it.
func (s *ContentApplyService) RequiresReview(ctx context.Context, tool string, resolved projectpaths.Resolved, tctx tools.ToolContext) (ReviewNeed, error) {
	if s == nil || s.Mgr == nil || s.Review == nil {
		return ReviewNeed{}, nil
	}
	root, path := tctx.ActiveRootPath(), resolved.DisplayPath
	if s.Workflow != nil {
		name, review, err := s.Workflow.ContentReview(ctx, tctx.Identity.SessionID)
		if err != nil {
			slog.WarnContext(ctx, "change refused: workflow review could not be read", "session_id", tctx.Identity.SessionID, "error", err)
			return ReviewNeed{}, (&toolrejection.ToolReject{
				Code: policycode.WorkflowReviewUnread, FailureClass: api.FailureClassOwnerError, Retryable: true,
				Data: map[string]any{"path": path, "tool": tool},
			}).WithCause(err)
		}
		if workflowReviewCovers(review, tool, root, path) {
			return ReviewNeed{Required: true, Workflow: name}, nil
		}
	}
	cfg := s.Review.Get(llm.SettingsScopeProject, root)
	return ReviewNeed{Required: toolcontract.MutatesContent(tool) && cfg.MatchesReviewPath(tool, root, path)}, nil
}

func stringOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func workflowReviewCovers(review *workflowdef.PhaseContentReview, tool, root, path string) bool {
	if review == nil || review.None || len(review.Tools) > 0 && !slices.Contains(review.Tools, tool) {
		return false
	}
	return len(review.Paths) == 0 || slices.ContainsFunc(review.Paths, func(pattern string) bool {
		return settings.PathPatternCovers(root, pattern, path)
	})
}

// PrepareReview decides once whether a file change requires review before the
// caller chooses between text, removal, or binary handling.
func (s *ContentApplyService) PrepareReview(ctx context.Context, tool string, resolved projectpaths.Resolved, tctx tools.ToolContext) (native.ContentReview, error) {
	need, err := s.RequiresReview(ctx, tool, resolved, tctx)
	if err != nil {
		return nil, err
	}
	if !need.Required {
		return nil, nil
	}
	return &preparedContentReview{
		service:  s,
		tool:     tool,
		resolved: resolved,
		workflow: need.Workflow,
	}, nil
}

// GateApply blocks until the user resolves content_apply, then returns the one
// host-composed byte sequence the native tool may write.
func (s *ContentApplyService) GateApply(ctx context.Context, tool string, resolved projectpaths.Resolved, before *string, after string, tctx tools.ToolContext) (string, error) {
	review, err := s.PrepareReview(ctx, tool, resolved, tctx)
	if err != nil {
		return "", err
	}
	if review == nil {
		return after, nil
	}
	return review.ApproveText(ctx, before, after, tctx)
}

type preparedContentReview struct {
	service  *ContentApplyService
	tool     string
	resolved projectpaths.Resolved
	workflow string
}

func (r *preparedContentReview) ApproveText(ctx context.Context, before *string, after string, tctx tools.ToolContext) (string, error) {
	path := r.resolved.DisplayPath
	// The invocation's content decisions key on the resolved destination.
	reviewedPath := r.resolved.Abs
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
	final, err := r.requestApproval(ctx, fmt.Sprintf("Review edit: %s", path), maskedBefore, maskedAfter, tctx)
	if err != nil {
		return "", err
	}
	if reviewedPath != "" {
		tctx.RecordContentApproval(reviewedPath, stringOrEmpty(maskedBefore), maskedAfter, final.FinalAfter)
	}
	return tctx.Effects.Secrets.Substitute(final.FinalAfter)
}

func (r *preparedContentReview) ApproveRemoval(ctx context.Context, before *string, tctx tools.ToolContext) error {
	path := r.resolved.DisplayPath
	var maskedBefore *string
	if before != nil {
		mb := tctx.Effects.Secrets.ReferenceEchoes(*before)
		maskedBefore = &mb
	} else {
		note := "Binary or non-text file"
		maskedBefore = &note
	}
	_, err := r.requestApproval(ctx, fmt.Sprintf("Review removal: %s", path), maskedBefore, "", tctx)
	return err
}

func (r *preparedContentReview) ApproveBinary(ctx context.Context, beforeSummary *string, afterSummary string, tctx tools.ToolContext) error {
	path := r.resolved.DisplayPath
	_, err := r.requestApproval(ctx, fmt.Sprintf("Review binary change: %s", path), beforeSummary, afterSummary, tctx)
	return err
}

func (r *preparedContentReview) requestApproval(ctx context.Context, title string, before *string, after string, tctx tools.ToolContext) (*hitl.ContentApplyResolve, error) {
	path := r.resolved.DisplayPath
	payload := &hitl.ContentApplyPayload{
		Tool:       r.tool,
		ToolCallID: tctx.Identity.ToolCallID,
		Path:       path,
		Before:     before,
		After:      after,
		Workflow:   r.workflow,
	}
	resp, err := r.service.Mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID:    tctx.Identity.SessionID,
		Kind:         api.CheckpointKindContentApply,
		Title:        title,
		ProjectID:    tctx.Identity.ProjectID,
		ContentApply: payload,
	})
	if err != nil {
		return nil, err
	}
	release := tools.HoldForApproval(tctx.Effects.Presence, resp.CheckpointID)
	final, err := hitl.WaitForCheckpoint(ctx, r.service.Mgr, resp.CheckpointID)
	release()
	if err != nil {
		return nil, err
	}
	if final.ContentResult == nil {
		switch final.Status {
		case hitl.DecisionStatusExpired:
			return nil, fmt.Errorf("%s", hitl.ErrContentApplyExpired)
		case hitl.DecisionStatusCanceled:
			return nil, context.Canceled
		default:
			return nil, fmt.Errorf("%s", hitl.ErrContentApplyUnresolved)
		}
	}
	switch final.ContentResult.Decision {
	case api.ContentApplyReject:
		reject := &toolrejection.ToolReject{
			Code: policycode.ContentApplyRejected,
			Data: map[string]any{"path": filepath.ToSlash(strings.TrimSpace(path))},
		}
		toolrejection.AttachUserGuidance(reject, final.ContentResult.Guidance)
		return nil, reject
	case api.ContentApplyApprove, api.ContentApplyApprovePartial:
		return final.ContentResult, nil
	default:
		return nil, fmt.Errorf("%s", hitl.ErrContentApplyUnresolved)
	}
}
