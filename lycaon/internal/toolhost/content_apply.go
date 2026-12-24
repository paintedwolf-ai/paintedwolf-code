package toolhost

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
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
	// Unread says that the review settings that may cover the file, or the
	// workflow's, cannot be read.
	Unread bool
}

// RequiresReview reports whether a change of the file at resolved by tool
// pauses for a person.
func (s *ContentApplyService) RequiresReview(ctx context.Context, tool string, resolved projectpaths.Resolved, tctx tools.ToolContext) ReviewNeed {
	if s == nil || s.Mgr == nil || s.Review == nil {
		return ReviewNeed{}
	}
	policy := s.policy(ctx, tctx)
	return policy.need(tool, policy.placer.Of(resolved.Abs), policy.placer.Deepest(resolved.Abs))
}

// ReviewsFileChanges lists the files of prepared changes that a person has to
// review: one at each end that asks, and for a folder the first inside it.
func (s *ContentApplyService) ReviewsFileChanges(ctx context.Context, tool string, changes []tools.FileChange, tctx tools.ToolContext) []gate.ContentReview {
	if s == nil || s.Mgr == nil || s.Review == nil {
		return nil
	}
	policy := s.policy(ctx, tctx)
	var out []gate.ContentReview
	for _, change := range changes {
		for _, end := range []string{change.Path, change.FromPath} {
			if end == "" {
				continue
			}
			place := policy.placer.Deepest(end)
			need := policy.need(tool, policy.placer.Of(end), place)
			if !need.Required && change.Folder {
				need, place = policy.needInFolder(ctx, tool, end, change)
			}
			if need.Required {
				out = append(out, gate.ContentReview{Path: displayPlace(tctx, place), Workflow: need.Workflow, Unread: need.Unread})
			}
		}
	}
	return out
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
	placer         tools.FilePlacer
	workflow       string
	workflowReview *workflowdef.PhaseContentReview
	workflowPaths  []settings.PathRule
	workflowUnread bool
	rules          settings.ReviewRules
	skips          []hitl.ContentReviewSkip
}

// policy reads the review in force. A skip list that cannot be read skips
// nothing.
func (s *ContentApplyService) policy(ctx context.Context, tctx tools.ToolContext) reviewPolicy {
	folders := tools.AttachedFolders(tctx)
	policy := reviewPolicy{placer: tools.NewFilePlacer(tctx), rules: s.Review.RulesFor(folders)}
	if s.Workflow != nil {
		name, review, err := s.Workflow.ContentReview(ctx, tctx.Identity.SessionID)
		policy.workflow, policy.workflowReview, policy.workflowUnread = name, review, err != nil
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
	return policy
}

func (p reviewPolicy) need(tool string, places []projectroot.Place, file projectroot.Place) ReviewNeed {
	if p.workflowCovers(tool, places) {
		return ReviewNeed{Required: true, Workflow: p.workflow}
	}
	if answer := p.rules.Asks(tool, places); answer != settings.ReviewNotAsked && !p.skipped(file) {
		return ReviewNeed{Required: true, Unread: answer == settings.ReviewUnread}
	}
	return ReviewNeed{Required: p.workflowUnread, Unread: p.workflowUnread}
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
func (p reviewPolicy) needInFolder(ctx context.Context, tool, end string, change tools.FileChange) (ReviewNeed, projectroot.Place) {
	folder := p.placer.Deepest(end)
	if p.rules.Empty() && len(p.workflowPaths) == 0 {
		return ReviewNeed{}, folder
	}
	var need ReviewNeed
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
			if need = p.need(tool, places, found); need.Required {
				return filepath.SkipAll
			}
			return nil
		})
		if err != nil {
			return ReviewNeed{Required: true}, folder
		}
		if need.Required {
			return need, found
		}
	}
	return ReviewNeed{}, folder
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
	need := s.RequiresReview(ctx, tool, resolved, tctx)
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
		Unread:     need.Unread,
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
