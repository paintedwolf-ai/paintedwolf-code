package toolhost

import (
	"context"
	"fmt"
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

// ContentApplyService gates filesystem writes behind content_apply checkpoints.
type ContentApplyService struct {
	Mgr      hitl.CheckpointManager
	Review   *settings.ReviewStore
	PhaseSrc SessionContentReviewSource
}

// RequiresReview reports whether a change of path's text by tool needs
// content_apply under merged policy. An error means the policy is unknown, so the change must not land.
func (s *ContentApplyService) RequiresReview(ctx context.Context, sessionID, projectDir, tool, path string) (bool, error) {
	if s == nil || s.Mgr == nil || s.Review == nil {
		return false, nil
	}
	cfg := s.Review.Get(llm.SettingsScopeProject, projectDir)
	if cfg.MatchesReviewPath(tool, path) {
		return true, nil
	}
	if s.PhaseSrc == nil {
		return false, nil
	}
	phase, err := s.PhaseSrc.PhaseContentReview(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf("read the workflow phase's review policy: %w", err)
	}
	return phaseRequiresReview(phase, tool, path), nil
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
		if !slices.ContainsFunc(phase.Tools, func(name string) bool { return toolcontract.ReviewNameCovers(name, tool) }) {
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
// host-composed byte sequence the native tool may write. Text that stays as it
// is needs no decision.
func (s *ContentApplyService) GateApply(ctx context.Context, tool, path string, before *string, after string, tctx tools.ToolContext) (string, error) {
	if before != nil && *before == after {
		return after, nil
	}
	review, err := s.RequiresReview(ctx, tctx.Identity.SessionID, tctx.ActiveRootPath(), tool, path)
	if err != nil {
		return "", err
	}
	if !review {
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
			return tctx.Effects.Secrets.RestoreReviewed(final, stringOrEmpty(before), after)
		}
	}

	final, err := s.decide(ctx, &hitl.ContentApplyPayload{
		Tool:       tool,
		ToolCallID: tctx.Identity.ToolCallID,
		Path:       path,
		Before:     maskedBefore,
		After:      maskedAfter,
	}, tctx)
	if err != nil {
		return "", err
	}
	if reviewedPath != "" {
		tctx.RecordContentApproval(reviewedPath, stringOrEmpty(maskedBefore), maskedAfter, final)
	}
	return tctx.Effects.Secrets.RestoreReviewed(final, stringOrEmpty(before), after)
}

// ReviewUncompared blocks until the user decides a change whose content has no
// comparison. It returns nil only when these exact bytes may land. The same
// bytes are asked about once in an invocation.
func (s *ContentApplyService) ReviewUncompared(ctx context.Context, tool, path string, change hitl.UncomparedContent, tctx tools.ToolContext) error {
	if change.BeforeSHA256 == change.AfterSHA256 {
		return nil
	}
	review, err := s.RequiresReview(ctx, tctx.Identity.SessionID, tctx.ActiveRootPath(), tool, path)
	if err != nil || !review {
		return err
	}
	resolved, err := projectpaths.ResolveWrite(ctx, nil, tctx, path)
	if err != nil {
		return err
	}
	if tctx.UncomparedDecision(resolved.Abs, change.BeforeSHA256, change.AfterSHA256) {
		return nil
	}
	if _, err := s.decide(ctx, &hitl.ContentApplyPayload{
		Tool: tool, ToolCallID: tctx.Identity.ToolCallID, Path: path, Uncompared: &change,
	}, tctx); err != nil {
		return err
	}
	tctx.RecordUncomparedApproval(resolved.Abs, change.BeforeSHA256, change.AfterSHA256)
	return nil
}

// decide asks the person and returns the final text of an approved change.
func (s *ContentApplyService) decide(ctx context.Context, payload *hitl.ContentApplyPayload, tctx tools.ToolContext) (string, error) {
	resp, err := s.Mgr.RequestCheckpoint(ctx, hitl.CheckpointRequest{
		SessionID:    tctx.Identity.SessionID,
		Kind:         api.CheckpointKindContentApply,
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
		case api.CheckpointStatusExpired:
			return "", fmt.Errorf("%s", hitl.ErrContentApplyExpired)
		case api.CheckpointStatusCanceled:
			return "", context.Canceled
		default:
			return "", fmt.Errorf("%s", hitl.ErrContentApplyUnresolved)
		}
	}
	switch final.ContentResult.Decision {
	case api.ContentApplyReject:
		reject := &toolrejection.ToolReject{
			Code: policycode.ContentApplyRejected,
			Data: map[string]any{"path": filepath.ToSlash(strings.TrimSpace(payload.Path))},
		}
		reject = toolrejection.WithUserGuidance(reject, final.ContentResult.Guidance)
		return "", reject
	case api.ContentApplyApprove, api.ContentApplyApprovePartial:
		return final.ContentResult.FinalAfter, nil
	default:
		return "", fmt.Errorf("%s", hitl.ErrContentApplyUnresolved)
	}
}
