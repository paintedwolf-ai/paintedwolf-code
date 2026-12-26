package session

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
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
		path := reviewedRefusalPath(refusal, in.ProjectDir)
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
			subject, subErr := pathgrant.BoundaryRefusalSubject(path, pathgrant.AccessRead, false)
			if subErr != nil {
				continue
			}
			_, _ = b.authorizeReadPath(ctx, command.SandboxReadPathAsk{
				AfterRefusal: true, SessionID: in.SessionID, ParentSessionID: in.ParentSessionID, ProjectID: in.ProjectID,
				ToolCallID: in.ToolCallID, ProjectDir: in.ProjectDir, ToolName: in.ToolName, Command: in.Command,
				SessionScratchRoot: in.SessionScratchRoot, SessionOutputRoot: in.SessionOutputRoot,
				ProposedReadPath: subject.Path, Subject: &subject, ReadDenyPaths: in.ReadDenyPaths,
			}, reviews.prepare)
		case confine.RecoverWriteRoot:
			subject, subErr := pathgrant.BoundaryRefusalSubject(path, pathgrant.AccessWrite, refusal.ReviewsDirectoryCreation())
			if subErr != nil {
				continue
			}
			ask := in.SandboxWriteRootAsk
			ask.AfterRefusal = true
			ask.ProposedWriteRoot = subject.Path
			ask.Subject = &subject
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
	approvals := reviews.approvals()
	req := approvals[0].Request
	action := *req.ProposedAction
	action.Invocation.ActionID = in.ActionID
	action.Invocation.ToolCallID = in.ToolCallID
	action.Invocation.Tool = in.ToolName
	action.Invocation.Args = map[string]any{"command": sandboxAskCommandSummary(in.Command)}
	action.Presentation.Command = sandboxAskCommandSummary(in.Command)
	plan, decision, err := hitl.ComposeCapabilityApprovals(action, approvals)
	if err != nil {
		return
	}
	req.Title = "Review file access for a later command"
	action = hitl.ComposedApprovalAction(action, approvals)
	req.ProposedAction, req.ApprovalPlan, req.Decision = &action, plan, decision
	req.ApprovalMatches = plan.Presentation.ApprovalRules
	req.ReviewKeys = hitl.PreparedReviewKeys(approvals)

	// Single-path post-refusal reviews without single-use ("Allow once") scope
	// share the exact scope, lifetime, and grant authority of a pre-execution ask
	// for the same normalized key (directory-creation reviews use a distinct
	// "create-directory:" key and stay separate). Serialize publication per key
	// so overlapping asks publish at most one card.
	var singleReview *preparedPathReview
	if len(reviews) == 1 && reviews[0].gate != nil && reviews[0].key != "" && !planOffersSingleUse(plan) {
		singleReview = &reviews[0]
		unlock := singleReview.gate.LockPublish(singleReview.invokingSessionID, singleReview.key)
		defer unlock()
		if b.hasActiveAsk(singleReview.invokingSessionID, singleReview.key) {
			published = true
			return
		}
		begin, existing := singleReview.gate.Begin(singleReview.invokingSessionID, singleReview.key, "")
		switch begin {
		case approvalstate.SandboxAskNoChat:
			return
		case approvalstate.SandboxAskJoin:
			if !checkpointTerminal(ctx, b.Checkpoints, existing) {
				published = true
				return
			}
			singleReview.gate.FinishCheckpoint(singleReview.invokingSessionID, singleReview.key, existing)
		case approvalstate.SandboxAskMint, approvalstate.SandboxAskSkipToolCall:
		}
	}
	resp, err := b.Checkpoints.RequestCheckpoint(ctx, req)
	published = err == nil
	if published && singleReview != nil && resp != nil && resp.CheckpointID != "" {
		singleReview.gate.RegisterPending(singleReview.invokingSessionID, singleReview.key, resp.CheckpointID)
	}
}

func reviewedRefusalPath(refusal confine.SandboxRefusal, projectDir string) string {
	if !filepath.IsAbs(refusal.Target) || strings.HasSuffix(refusal.Target, " (deleted)") {
		return ""
	}
	switch refusal.Layer {
	case confine.FloorReadConfigured, confine.FloorReadKeyMaterial, confine.FloorProtected:
		return refusal.Target
	case confine.FloorAgentPolicy:
		if confine.AgentPolicyFolder(refusal.Target, projectDir) {
			return refusal.Target
		}
		return ""
	case confine.FloorOutsideWriteRoots, confine.FloorBaseline:
		if refusal.ReviewsDirectoryCreation() {
			return refusal.Target
		}
		return refusal.Layer.Recovery().GrantPath(refusal.Target)
	default:
		return ""
	}
}
