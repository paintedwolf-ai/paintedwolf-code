package session

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// ReviewPathRefusals collects only refusals correlated to the failed action.
// A decision records future authority without continuing the finished command.
func (b *WriteRootCheckpointBroker) ReviewPathRefusals(ctx context.Context, in command.PathRefusalReview) {
	obs := in.Observation
	if b == nil || b.Checkpoints == nil || in.ToolCallID == "" || ctx.Err() != nil ||
		!obs.Applied || obs.Running || len(obs.FailedStages) == 0 ||
		(obs.TerminationReason != "" && obs.TerminationReason != string(bgprocess.TerminationExited)) {
		return
	}
	var reviews preparedPathReviews
	var claims []string
	published := false
	defer func() {
		if !published {
			for _, key := range claims {
				b.pathReviewClaims.Delete(key)
			}
		}
	}()
	type reviewKey struct {
		recovery confine.RefusalRecovery
		path     string
	}
	seen := make(map[reviewKey]bool)
	for _, refusal := range obs.Refusals.With(confine.RecoverWriteRoot, confine.RecoverReadPath) {
		path := reviewedRefusalPath(refusal)
		if path == "" {
			continue
		}
		key := reviewKey{recovery: refusal.Recovery, path: path}
		if seen[key] {
			continue
		}
		seen[key] = true
		before := len(reviews)
		switch refusal.Recovery {
		case confine.RecoverReadPath:
			_, _ = b.authorizeReadPath(ctx, command.SandboxReadPathAsk{
				AfterRefusal: true, SessionID: in.SessionID, ParentSessionID: in.ParentSessionID, ProjectID: in.ProjectID,
				ToolCallID: in.ToolCallID, ProjectDir: in.ProjectDir, ToolName: in.ToolName, Command: in.Command,
				SessionScratchRoot: in.SessionScratchRoot, SessionOutputRoot: in.SessionOutputRoot,
				ProposedReadPath: path, ReadDenyPaths: in.ReadDenyPaths,
			}, reviews.prepare)
		case confine.RecoverWriteRoot:
			ask := in.SandboxWriteRootAsk
			ask.AfterRefusal = true
			ask.ProposedWriteRoot = path
			ask.CreateDirectory = refusal.ReviewsDirectoryCreation()
			_, _ = b.authorizeWriteRoot(ctx, ask, reviews.prepare)
		case confine.RecoverCredentialStore, confine.RecoverSocketPath, confine.RecoverLocalListen,
			confine.RecoverProcessControl, confine.RecoverOutboundPort, confine.RecoverHostExecution, confine.RecoverNone:
			continue
		}
		if len(reviews) == before {
			continue
		}
		claim := strings.Join([]string{in.SessionID, in.ToolCallID, string(refusal.Recovery), path}, "\x00")
		if _, exists := b.pathReviewClaims.LoadOrStore(claim, struct{}{}); exists {
			reviews = reviews[:before]
			continue
		}
		claims = append(claims, claim)
	}
	if len(reviews) == 0 || ctx.Err() != nil {
		return
	}
	req := reviews[0].Request
	action := *req.ProposedAction
	action.Invocation.ActionID = in.ActionID
	action.Invocation.ToolCallID = in.ToolCallID
	action.Invocation.Tool = in.ToolName
	action.Invocation.Args = map[string]any{"command": sandboxAskCommandSummary(in.Command)}
	action.Presentation.Command = sandboxAskCommandSummary(in.Command)
	plan, decision, err := hitl.ComposeCapabilityApprovals(action, reviews)
	if err != nil {
		return
	}
	req.Title = "Review file access for a later command"
	req.ProposedAction, req.ApprovalPlan, req.Decision = &action, plan, decision
	req.ApprovalMatches = plan.Presentation.ApprovalRules
	req.ReviewKeys = hitl.PreparedReviewKeys(reviews)
	_, err = b.Checkpoints.RequestCheckpoint(ctx, req)
	published = err == nil
}

func reviewedRefusalPath(refusal confine.SandboxRefusal) string {
	if !filepath.IsAbs(refusal.Target) || strings.HasSuffix(refusal.Target, " (deleted)") {
		return ""
	}
	switch refusal.Layer {
	case confine.FloorReadConfigured, confine.FloorReadKeyMaterial, confine.FloorProtected:
		return refusal.Target
	case confine.FloorOutsideWriteRoots, confine.FloorBaseline:
		if refusal.ReviewsDirectoryCreation() {
			return refusal.Target
		}
		return refusal.Layer.Recovery().GrantPath(refusal.Target)
	default:
		return ""
	}
}
