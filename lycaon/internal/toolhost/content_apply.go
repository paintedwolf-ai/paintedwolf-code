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
	"github.com/lycaon/lycaon/internal/projectroot"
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
	root, path := resolvedRootAndPath(resolved, tctx)
	folders := tools.ProjectFolders(tctx)
	if s.Workflow != nil {
		name, review, err := s.Workflow.ContentReview(ctx, tctx.Identity.SessionID)
		if err != nil {
			slog.WarnContext(ctx, "change refused: workflow review could not be read", "session_id", tctx.Identity.SessionID, "error", err)
			return ReviewNeed{}, (&toolrejection.ToolReject{
				Code: policycode.WorkflowReviewUnread, FailureClass: api.FailureClassOwnerError, Retryable: true,
				Data: map[string]any{"path": resolved.DisplayPath, "tool": tool},
			}).WithCause(err)
		}
		if workflowReviewCoversResolved(review, tool, "", folders, resolved, root, path) {
			return ReviewNeed{Required: true, Workflow: name}, nil
		}
	}
	cfg := s.Review.Get(llm.SettingsScopeProject, root)
	return ReviewNeed{Required: toolcontract.MutatesContent(tool) && cfg.MatchesReviewPath(tool, root, path) && !s.exceptions(ctx, tctx.Identity.ProjectID).contains(reviewTarget(tctx, resolved), confine.FoldsCase(resolved.Abs))}, nil
}

// ReviewNeedForChanges reports whether any prepared file change requires a
// person's review under the active workflow or project/device review rules.
func (s *ContentApplyService) ReviewNeedForChanges(ctx context.Context, tool string, action hitl.ProposedAction, changes []tools.FileChange) (string, bool, error) {
	if s == nil || (s.Workflow == nil && s.Review == nil) {
		return "", false, nil
	}
	var fileChanges []tools.FileChange
	for _, change := range changes {
		if change.ChangesFiles() {
			fileChanges = append(fileChanges, change)
		}
	}
	if len(fileChanges) == 0 {
		return "", false, nil
	}
	if s.Workflow != nil {
		name, review, err := s.Workflow.ContentReview(ctx, action.Scope.SessionID)
		if err != nil {
			slog.WarnContext(ctx, "change refused: workflow review could not be read", "session_id", action.Scope.SessionID, "error", err)
			firstPath := fileChanges[0].Preview.Path
			if firstPath == "" {
				firstPath = fileChanges[0].Path
			}
			return "", false, (&toolrejection.ToolReject{
				Code: policycode.WorkflowReviewUnread, FailureClass: api.FailureClassOwnerError, Retryable: true,
				Data: map[string]any{"path": firstPath, "tool": tool},
			}).WithCause(err)
		}
		if workflowReviewCoversPlaces(review, tool, action.Invocation.EntryTool, action.Scope.Folders, action.Invocation.Places) {
			return name, true, nil
		}
	}
	if s.Review != nil {
		skips := s.exceptions(ctx, action.Scope.ProjectID)
		configs := make(map[string]settings.ReviewConfig)
		for _, places := range action.Invocation.Places {
			_, covered := places.FindFile(func(aliases []projectroot.Place) bool {
				var required bool
				for _, place := range aliases {
					target := hitl.ContentReviewTarget{RootID: place.Root.ID, Path: place.Rel}
					if target.Path == "" {
						target.Path = place.Abs
					}
					if skips.contains(target, place.FoldsCase) {
						return false
					}
					root := place.Root.Path
					if root == "" {
						root = action.Scope.ProjectDir
					}
					cfg, loaded := configs[root]
					if !loaded {
						cfg = s.Review.Get(llm.SettingsScopeProject, root)
						configs[root] = cfg
					}
					required = required || cfg.MatchesReviewPath(tool, root, target.Path)
				}
				return required
			})
			if covered {
				return "", true, nil
			}
		}
	}
	return "", false, nil
}

func resolvedRootAndPath(resolved projectpaths.Resolved, tctx tools.ToolContext) (string, string) {
	root := resolved.Root.Path
	if root == "" {
		root = tctx.ActiveRootPath()
	}
	path := resolved.ScopeRel
	if path == "" {
		path = resolved.Abs
	}
	if path == "" {
		path = resolved.DisplayPath
	}
	return root, path
}

type reviewExceptions []hitl.ContentReviewSkip

func (s *ContentApplyService) exceptions(ctx context.Context, projectID string) reviewExceptions {
	if s.Skips == nil {
		return nil
	}
	skips, err := s.Skips.List(ctx, projectID, time.Now())
	if err != nil {
		// A partial list cannot exempt any file from review.
		slog.WarnContext(ctx, "review exceptions unavailable", "project_id", projectID, "error", err)
		return nil
	}
	return skips
}

func (skips reviewExceptions) contains(target hitl.ContentReviewTarget, folds bool) bool {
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

func workflowReviewMatchesTool(review *workflowdef.PhaseContentReview, tool, entryTool string) bool {
	if review == nil || review.None {
		return false
	}
	if len(review.Tools) == 0 {
		return true
	}
	return slices.ContainsFunc(review.Tools, func(name string) bool {
		return toolcontract.ReviewNameCovers(name, tool) || entryTool != "" && toolcontract.ReviewNameCovers(name, entryTool)
	})
}

func workflowReviewCoversResolved(review *workflowdef.PhaseContentReview, tool, entryTool string, folders []projectroot.RootRef, resolved projectpaths.Resolved, root, path string) bool {
	if !workflowReviewMatchesTool(review, tool, entryTool) {
		return false
	}
	if len(review.Paths) == 0 {
		return true
	}
	return slices.ContainsFunc(review.Paths, func(pattern string) bool {
		if resolved.Abs != "" && len(folders) > 0 {
			place := projectroot.Place{
				Root:      resolved.Root,
				Rel:       resolved.ScopeRel,
				Abs:       filepath.ToSlash(resolved.Abs),
				FoldsCase: confine.FoldsCase(resolved.Abs),
			}
			if settings.PathRuleEverywhere(pattern, folders).Covers(place) {
				return true
			}
		}
		return settings.PathPatternCovers(root, pattern, path)
	})
}

func workflowReviewCoversPlaces(review *workflowdef.PhaseContentReview, tool, entryTool string, folders []projectroot.RootRef, allPlaces []projectroot.FilePlaces) bool {
	if !workflowReviewMatchesTool(review, tool, entryTool) {
		return false
	}
	if len(review.Paths) == 0 {
		return true
	}
	for _, pattern := range review.Paths {
		rule := settings.PathRuleEverywhere(pattern, folders)
		for _, places := range allPlaces {
			if _, covered := places.Find(rule.Covers); covered {
				return true
			}
		}
	}
	return false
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
			return tctx.Effects.Secrets.RestoreReviewed(final, stringOrEmpty(before), after)
		}
	}
	final, err := r.requestApproval(ctx, fmt.Sprintf("Review edit: %s", path), maskedBefore, maskedAfter, false, tctx)
	if err != nil {
		return "", err
	}
	if reviewedPath != "" {
		tctx.RecordContentApproval(reviewedPath, stringOrEmpty(maskedBefore), maskedAfter, final.FinalAfter)
	}
	return tctx.Effects.Secrets.RestoreReviewed(final.FinalAfter, stringOrEmpty(before), after)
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
	_, err := r.requestApproval(ctx, fmt.Sprintf("Review removal: %s", path), maskedBefore, "", true, tctx)
	return err
}

func (r *preparedContentReview) ApproveBinary(ctx context.Context, beforeSummary *string, afterSummary string, tctx tools.ToolContext) error {
	path := r.resolved.DisplayPath
	_, err := r.requestApproval(ctx, fmt.Sprintf("Review binary change: %s", path), beforeSummary, afterSummary, true, tctx)
	return err
}

func (r *preparedContentReview) requestApproval(ctx context.Context, title string, before *string, after string, wholeOnly bool, tctx tools.ToolContext) (*hitl.ContentApplyResolve, error) {
	path := r.resolved.DisplayPath
	payload := &hitl.ContentApplyPayload{
		Tool:       r.tool,
		ToolCallID: tctx.Identity.ToolCallID,
		Path:       path,
		Before:     before,
		After:      after,
		Target:     reviewTarget(tctx, r.resolved),
		Workflow:   r.workflow,
		WholeOnly:  wholeOnly,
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
		case api.CheckpointStatusExpired:
			return nil, fmt.Errorf("%s", hitl.ErrContentApplyExpired)
		case api.CheckpointStatusCanceled:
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
		reject = toolrejection.WithUserGuidance(reject, final.ContentResult.Guidance)
		return nil, reject
	case api.ContentApplyApprove:
		return final.ContentResult, nil
	case api.ContentApplyApprovePartial:
		if wholeOnly {
			return nil, hitl.ErrContentApplySelectionInvalid
		}
		return final.ContentResult, nil
	default:
		return nil, fmt.Errorf("%s", hitl.ErrContentApplyUnresolved)
	}
}
