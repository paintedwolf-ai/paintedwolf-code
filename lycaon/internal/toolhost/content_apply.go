package toolhost

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/settings"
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

// ReviewNeed reports whether a person reviews a change.
type ReviewNeed struct {
	Required bool
	// Workflow names the workflow that asks, when one does.
	Workflow string
	// Unread says that a changed folder cannot be read through, so a review may
	// cover files in it.
	Unread bool
}

// RequiresReview reports whether a change of the file at resolved by tool
// pauses for a person. A review that may cover the file and cannot be read
// refuses the change, because a person cannot answer for it.
func (s *ContentApplyService) RequiresReview(ctx context.Context, tool string, resolved projectpaths.Resolved, tctx tools.ToolContext) (ReviewNeed, error) {
	if s == nil || s.Mgr == nil || s.Review == nil {
		return ReviewNeed{}, nil
	}
	policy, err := s.policy(ctx, tool, resolved.DisplayPath, tctx)
	if err != nil {
		return ReviewNeed{}, err
	}
	return policy.need(tool, policy.placer.Of(resolved.Abs), policy.placer.Deepest(resolved.Abs))
}

// ReviewsFileChanges lists the files of prepared changes that a person has to
// review: one at each end that asks, and for a folder the first inside it.
func (s *ContentApplyService) ReviewsFileChanges(ctx context.Context, tool string, changes []tools.FileChange, tctx tools.ToolContext) ([]gate.ContentReview, error) {
	if s == nil || s.Mgr == nil || s.Review == nil || len(changes) == 0 {
		return nil, nil
	}
	policy, err := s.policy(ctx, tool, displayPlace(tctx, tools.NewFilePlacer(tctx).Deepest(changes[0].Path)), tctx)
	if err != nil {
		return nil, err
	}
	var out []gate.ContentReview
	for _, change := range changes {
		for _, end := range []string{change.Path, change.FromPath} {
			if end == "" {
				continue
			}
			place := policy.placer.Deepest(end)
			need, err := policy.need(tool, policy.placer.Of(end), place)
			if err == nil && !need.Required && change.Folder {
				need, place, err = policy.needInFolder(ctx, tool, end, change)
			}
			if err != nil {
				return nil, err
			}
			if need.Required {
				out = append(out, gate.ContentReview{Path: displayPlace(tctx, place), Workflow: need.Workflow, Unread: need.Unread})
			}
		}
	}
	return out, nil
}

func displayPlace(tctx tools.ToolContext, place projectroot.Place) string {
	if place.Root.ID == "" {
		return place.Rel
	}
	return projectroot.DisplayPath(tctx.Source.Roots, tctx.Source.ActiveRootID, place.Root.ID, place.Rel)
}

// reviewPolicy is what asks for review in one invocation: the workflow in
// force, and the review rules without the files a person left out of them.
type reviewPolicy struct {
	tctx           tools.ToolContext
	placer         tools.FilePlacer
	workflow       string
	workflowReview *workflowdef.PhaseContentReview
	workflowPaths  []settings.PathRule
	rules          settings.ReviewRules
	skips          []hitl.ContentReviewSkip
}

// policy reads the review in force for a change at path. A skip list that
// cannot be read skips nothing.
func (s *ContentApplyService) policy(ctx context.Context, tool, path string, tctx tools.ToolContext) (reviewPolicy, error) {
	folders := tools.ProjectFolders(tctx)
	policy := reviewPolicy{tctx: tctx, placer: tools.NewFilePlacer(tctx), rules: s.Review.RulesFor(folders)}
	if s.Workflow != nil {
		name, review, err := s.Workflow.ContentReview(ctx, tctx.Identity.SessionID)
		if err != nil {
			slog.WarnContext(ctx, "change refused: workflow review could not be read", "session_id", tctx.Identity.SessionID, "error", err)
			return reviewPolicy{}, &toolrejection.ToolReject{
				Code: policycode.WorkflowReviewUnread, FailureClass: api.FailureClassOwnerError, Retryable: true,
				Data: map[string]any{"path": path, "tool": tool},
			}
		}
		policy.workflow, policy.workflowReview = name, review
		if review != nil {
			for _, pattern := range review.Paths {
				policy.workflowPaths = append(policy.workflowPaths, settings.PathRuleEverywhere(pattern, folders))
			}
		}
	}
	if s.Skips != nil {
		if skips, err := s.Skips.List(ctx, tctx.Identity.ProjectID, time.Now()); err == nil {
			policy.skips = skips
		}
	}
	return policy, nil
}

func (p reviewPolicy) need(tool string, places []projectroot.Place, file projectroot.Place) (ReviewNeed, error) {
	if p.workflowCovers(tool, places) {
		return ReviewNeed{Required: true, Workflow: p.workflow}, nil
	}
	if p.skipped(file) {
		return ReviewNeed{}, nil
	}
	if p.rules.Asks(tool, places) {
		return ReviewNeed{Required: true}, nil
	}
	if unread, ok := p.rules.Unread(places); ok {
		detail := unread.Detail
		if unread.Folder.ID != p.tctx.Source.ActiveRootID && unread.Folder.Label != "" {
			detail = "@" + unread.Folder.Label + "/" + detail
		}
		return ReviewNeed{}, &toolrejection.ToolReject{
			Code: policycode.ReviewSettingsUnreadable,
			Data: map[string]any{"path": displayPlace(p.tctx, file), "tool": tool, "detail": detail},
		}
	}
	return ReviewNeed{}, nil
}

func (p reviewPolicy) workflowCovers(tool string, places []projectroot.Place) bool {
	review := p.workflowReview
	if review == nil || review.None || len(review.Tools) > 0 && !settings.ReviewNamesTool(review.Tools, tool) {
		return false
	}
	return len(review.Paths) == 0 || slices.ContainsFunc(p.workflowPaths, func(rule settings.PathRule) bool {
		return slices.ContainsFunc(places, rule.Covers)
	})
}

func (p reviewPolicy) skipped(file projectroot.Place) bool {
	target := reviewTarget(file)
	return slices.ContainsFunc(p.skips, func(skip hitl.ContentReviewSkip) bool { return skip.Same(target, file.FoldsCase) })
}

// needInFolder looks for a file that asks among those a folder's change takes
// from end or puts there. A folder that cannot be read through asks itself.
func (p reviewPolicy) needInFolder(ctx context.Context, tool, end string, change tools.FileChange) (ReviewNeed, projectroot.Place, error) {
	folder := p.placer.Deepest(end)
	if p.rules.Empty() && len(p.workflowPaths) == 0 {
		return ReviewNeed{}, folder, nil
	}
	var need ReviewNeed
	var refused error
	var found projectroot.Place
	for _, dir := range slices.Compact([]string{end, cmp.Or(change.FromPath, end)}) {
		err := filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) && file == dir {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return ctx.Err()
			}
			rel, err := filepath.Rel(dir, file)
			if err != nil {
				return err
			}
			places := p.placer.Below(end, rel)
			found = tools.InnermostPlace(places)
			if need, refused = p.need(tool, places, found); refused != nil || need.Required {
				return filepath.SkipAll
			}
			return nil
		})
		if err != nil {
			return ReviewNeed{Required: true, Unread: true}, folder, ctx.Err()
		}
		if refused != nil || need.Required {
			return need, found, refused
		}
	}
	return ReviewNeed{}, folder, nil
}

// reviewTarget names a file for the skips a person sets.
func reviewTarget(file projectroot.Place) hitl.ContentReviewTarget {
	if file.Root.ID == "" {
		return hitl.ContentReviewTarget{Path: file.Abs}
	}
	return hitl.ContentReviewTarget{RootID: file.Root.ID, Path: file.Rel}
}

func stringOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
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
		Target:     reviewTarget(tools.NewFilePlacer(tctx).Deepest(resolved.Abs)),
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
