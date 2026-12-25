package toolhost

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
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

// ContentReviewSkipSource lists the files a person left out of the review settings.
type ContentReviewSkipSource interface {
	List(ctx context.Context, projectID string, now time.Time) ([]hitl.ContentReviewSkip, error)
}

// ContentApplyService gates filesystem writes behind content_apply checkpoints.
type ContentApplyService struct {
	Mgr      hitl.CheckpointManager
	Review   *settings.ReviewStore
	Workflow WorkflowReviewSource
	Skips    ContentReviewSkipSource
}

// ReviewNeed reports whether a person reviews a change. Workflow names the
// workflow that asks, when one does.
type ReviewNeed struct {
	Required bool
	Workflow string
}

// RequiresReview reports whether this change pauses for a person: because the
// workflow in force asks, or because a review rule of the project or device
// does and nobody left this file out of them. A workflow's review that cannot
// be read refuses the change, because a person cannot answer for it.
func (s *ContentApplyService) RequiresReview(ctx context.Context, tool string, resolved projectpaths.Resolved, tctx tools.ToolContext) (ReviewNeed, error) {
	if s == nil || s.Mgr == nil || s.Review == nil {
		return ReviewNeed{}, nil
	}
	root, path := tctx.ActiveRootPath(), resolved.DisplayPath
	if s.Workflow != nil {
		name, review, err := s.Workflow.ContentReview(ctx, tctx.Identity.SessionID)
		if err != nil {
			slog.WarnContext(ctx, "change refused: workflow review could not be read", "session_id", tctx.Identity.SessionID, "error", err)
			return ReviewNeed{}, &toolrejection.ToolReject{
				Code: policycode.WorkflowReviewUnread, FailureClass: api.FailureClassOwnerError, Retryable: true,
				Data: map[string]any{"path": path, "tool": tool},
			}
		}
		if workflowReviewCovers(review, tool, root, path) {
			return ReviewNeed{Required: true, Workflow: name}, nil
		}
	}
	cfg := s.Review.Get(llm.SettingsScopeProject, root)
	return ReviewNeed{Required: toolcontract.MutatesContent(tool) && cfg.MatchesReviewPath(tool, root, path) && !s.skipped(ctx, resolved, tctx)}, nil
}

func (s *ContentApplyService) skipped(ctx context.Context, resolved projectpaths.Resolved, tctx tools.ToolContext) bool {
	if s.Skips == nil {
		return false
	}
	skips, err := s.Skips.List(ctx, tctx.Identity.ProjectID, time.Now())
	if err != nil || len(skips) == 0 {
		return false
	}
	target, folds := reviewTarget(tctx, resolved), confine.FoldsCase(resolved.Abs)
	return slices.ContainsFunc(skips, func(skip hitl.ContentReviewSkip) bool { return skip.Same(target, folds) })
}

// reviewTarget names the file an edit lands in, after links, by its place in
// the caller's copy of an attached folder.
func reviewTarget(tctx tools.ToolContext, resolved projectpaths.Resolved) hitl.ContentReviewTarget {
	abs := fspath.CanonicalPath(resolved.Abs)
	if abs == "" {
		return hitl.ContentReviewTarget{}
	}
	target := hitl.ContentReviewTarget{Path: filepath.ToSlash(abs)}
	deepest := ""
	for _, root := range tctx.Source.Roots {
		dir, err := tools.CallerRootDir(tctx, root)
		if err != nil {
			continue
		}
		dir = fspath.CanonicalPath(dir)
		rel, err := filepath.Rel(dir, abs)
		if err != nil || !filepath.IsLocal(rel) || len(dir) < len(deepest) {
			continue
		}
		deepest = dir
		target = hitl.ContentReviewTarget{RootID: root.ID, Path: filepath.ToSlash(rel)}
	}
	return target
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

// GateApply blocks until the user resolves content_apply, then returns the one
// host-composed byte sequence the native tool may write.
func (s *ContentApplyService) GateApply(ctx context.Context, tool string, resolved projectpaths.Resolved, before *string, after string, tctx tools.ToolContext) (string, error) {
	need, err := s.RequiresReview(ctx, tool, resolved, tctx)
	if err != nil {
		return "", err
	}
	if !need.Required {
		return after, nil
	}
	path := resolved.DisplayPath
	// The invocation's content decisions key on the resolved destination.
	reviewedPath := resolved.Abs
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
		Target:     reviewTarget(tctx, resolved),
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
