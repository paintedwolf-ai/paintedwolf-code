package toolhost

import (
	"context"
	"fmt"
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
	"github.com/lycaon/lycaon/pkg/api"
)

// PhaseContentReview describes active workflow phase edit-review policy.
type PhaseContentReview struct {
	Tools []string
	Paths []string
}

// SessionContentReviewSource returns phase-scoped content review when a workflow run is active.
type SessionContentReviewSource interface {
	PhaseContentReview(ctx context.Context, sessionID string) (*PhaseContentReview, error)
}

// ContentReviewSkipSource lists the files a person left out of the review settings.
type ContentReviewSkipSource interface {
	List(ctx context.Context, projectID string, now time.Time) ([]hitl.ContentReviewSkip, error)
}

// ContentApplyService gates filesystem writes behind content_apply checkpoints.
type ContentApplyService struct {
	Mgr      hitl.CheckpointManager
	Review   *settings.ReviewStore
	PhaseSrc SessionContentReviewSource
	Skips    ContentReviewSkipSource
}

// RequiresReview reports whether this edit pauses for a person. A review the
// workflow phase asks for always does; one the settings ask for does unless a
// person left this file out. Policy that cannot be read asks.
func (s *ContentApplyService) RequiresReview(ctx context.Context, tool string, resolved projectpaths.Resolved, tctx tools.ToolContext) bool {
	if s == nil || s.Mgr == nil || s.Review == nil {
		return false
	}
	path := resolved.DisplayPath
	if s.PhaseSrc != nil {
		phase, err := s.PhaseSrc.PhaseContentReview(ctx, tctx.Identity.SessionID)
		if err != nil || phaseRequiresReview(phase, tool, path) {
			return true
		}
	}
	cfg := s.Review.Get(llm.SettingsScopeProject, tctx.ActiveRootPath())
	return toolcontract.MutatesContent(tool) && cfg.MatchesReviewPath(tool, path) && !s.skipped(ctx, resolved, tctx)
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

func phaseRequiresReview(phase *PhaseContentReview, tool, path string) bool {
	if phase == nil {
		return false
	}
	if len(phase.Tools) > 0 {
		match := false
		for _, t := range phase.Tools {
			if t == tool {
				match = true
				break
			}
		}
		if !match {
			return false
		}
	}
	if len(phase.Paths) > 0 {
		for _, p := range phase.Paths {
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
func (s *ContentApplyService) GateApply(ctx context.Context, tool string, resolved projectpaths.Resolved, before *string, after string, tctx tools.ToolContext) (string, error) {
	if !s.RequiresReview(ctx, tool, resolved, tctx) {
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
