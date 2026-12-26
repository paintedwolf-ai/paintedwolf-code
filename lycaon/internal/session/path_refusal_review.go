package session

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type pathRefusalReviewKey struct {
	recovery confine.RefusalRecovery
	path     string
}

// ReviewPathRefusals asks once about the refused paths of a failed action and,
// when the caller awaits it, returns the answers. A decision records future
// authority without continuing the finished command.
func (b *WriteRootCheckpointBroker) ReviewPathRefusals(ctx context.Context, in command.PathRefusalReview) []confine.AccessReview {
	obs := in.Observation
	if b == nil || b.Checkpoints == nil || in.ToolCallID == "" || ctx.Err() != nil ||
		!obs.Applied || obs.Running || len(obs.FailedStages) == 0 ||
		(obs.TerminationReason != "" && obs.TerminationReason != string(bgprocess.TerminationExited)) {
		return nil
	}
	for {
		reviews, asked, answered, claims := b.preparePathRefusals(ctx, in)
		releaseClaims := func() {
			for _, key := range claims {
				b.pathReviewClaims.Delete(key)
			}
		}
		if len(reviews) == 0 || ctx.Err() != nil {
			releaseClaims()
			return answered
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
			releaseClaims()
			return answered
		}
		req.Title = "Review blocked file access"
		action = hitl.ComposedApprovalAction(action, approvals)
		req.ProposedAction, req.ApprovalPlan, req.Decision = &action, plan, decision
		req.ApprovalMatches = plan.Presentation.ApprovalRules
		req.ReviewKeys = hitl.PreparedReviewKeys(approvals)

		checkpointID, waitDone, retry, err := b.publishPathReview(ctx, in, reviews, req)
		if retry {
			releaseClaims()
			continue
		}
		if waitDone != nil {
			releaseClaims()
			if !in.Await {
				return answered
			}
			select {
			case <-ctx.Done():
				return answered
			case <-waitDone:
				continue
			}
		}
		if err != nil {
			releaseClaims()
		}
		if checkpointID == "" || !in.Await || b.ApprovalsDisabled != nil && b.ApprovalsDisabled(in.ProjectDir) {
			return answered
		}
		answer, err := settleSandboxAsk(ctx, b.Checkpoints, checkpointID)
		if err != nil {
			if errors.Is(err, hitl.ErrCheckpointNotFound) || errors.Is(err, hitl.ErrCheckpointUnreadable) {
				return answered
			}
			if b.checkpointPending(ctx, checkpointID) {
				return append(answered, pendingReviews(asked)...)
			}
			return answered
		}
		return append(answered, answerReviews(asked, answer)...)
	}
}

func (b *WriteRootCheckpointBroker) preparePathRefusals(ctx context.Context, in command.PathRefusalReview) (reviews preparedPathReviews, asked []confine.AccessReview, answered []confine.AccessReview, claims []string) {
	seen := make(map[pathRefusalReviewKey]bool)
	for _, refusal := range in.Observation.Refusals.With(confine.RecoverWriteRoot, confine.RecoverReadPath) {
		path := refusal.ReviewPath()
		if path == "" {
			continue
		}
		key := pathRefusalReviewKey{recovery: refusal.Recovery, path: path}
		if seen[key] {
			continue
		}
		seen[key] = true
		before := len(reviews)
		review := confine.AccessReview{Access: refusal.ReviewAccess(), Path: path}
		authorized, denial := b.checkPathRefusal(ctx, in, refusal, reviews.prepare)
		// Only refusals the run's own confinement rules denied carry RecoverWriteRoot
		// or RecoverReadPath, so being authorized now means access opened during the run.
		switch {
		case authorized:
			review.Answer = confine.AccessApproved
			answered = append(answered, review)
		case denial == isolation.PathDenialPriorUserDeclined:
			review.Answer = confine.AccessDeclined
			answered = append(answered, review)
		}
		if len(reviews) == before {
			continue
		}
		reviews[len(reviews)-1].refusal = refusal
		claim := strings.Join([]string{in.SessionID, in.ToolCallID, string(refusal.Recovery), path}, "\x00")
		if _, exists := b.pathReviewClaims.LoadOrStore(claim, struct{}{}); exists {
			reviews = reviews[:before]
			continue
		}
		claims = append(claims, claim)
		asked = append(asked, review)
	}
	return reviews, asked, answered, claims
}

func (b *WriteRootCheckpointBroker) checkPathRefusal(ctx context.Context, in command.PathRefusalReview, refusal confine.SandboxRefusal, review sandboxPathReview) (authorized bool, denial isolation.PathDenialCause) {
	path := refusal.ReviewPath()
	if path == "" {
		return false, isolation.PathDenialNone
	}
	switch refusal.Recovery {
	case confine.RecoverReadPath:
		subject, subErr := pathgrant.BoundaryRefusalSubject(path, pathgrant.AccessRead, false)
		if subErr != nil {
			return false, isolation.PathDenialNone
		}
		result, _ := b.authorizeReadPath(ctx, command.SandboxReadPathAsk{
			AfterRefusal: true, SessionID: in.SessionID, ParentSessionID: in.ParentSessionID, ProjectID: in.ProjectID,
			ToolCallID: in.ToolCallID, ProjectDir: in.ProjectDir, ToolName: in.ToolName, Command: in.Command,
			SessionScratchRoot: in.SessionScratchRoot, SessionOutputRoot: in.SessionOutputRoot,
			ProposedReadPath: subject.Path, Subject: &subject, ReadDenyPaths: in.ReadDenyPaths,
		}, review)
		return result.Authorized, result.DenialCause
	case confine.RecoverWriteRoot:
		subject, subErr := pathgrant.BoundaryRefusalSubject(path, pathgrant.AccessWrite, refusal.ReviewsDirectoryCreation())
		if subErr != nil {
			return false, isolation.PathDenialNone
		}
		ask := in.SandboxWriteRootAsk
		ask.AfterRefusal = true
		ask.ProposedWriteRoot = subject.Path
		ask.Subject = &subject
		ask.CreateDirectory = refusal.ReviewsDirectoryCreation()
		result, _ := b.authorizeWriteRoot(ctx, ask, review)
		return result.Authorized, result.DenialCause
	case confine.RecoverCredentialStore, confine.RecoverSocketPath, confine.RecoverLocalListen,
		confine.RecoverProcessControl, confine.RecoverOutboundPort, confine.RecoverHostExecution, confine.RecoverNone:
		return false, isolation.PathDenialNone
	}
	return false, isolation.PathDenialNone
}

// checkpointPending reports whether checkpointID was read and is still pending.
func (b *WriteRootCheckpointBroker) checkpointPending(ctx context.Context, checkpointID string) bool {
	if b == nil || b.Checkpoints == nil || strings.TrimSpace(checkpointID) == "" {
		return false
	}
	resp, err := b.Checkpoints.PollCheckpoint(context.WithoutCancel(ctx), checkpointID)
	return err == nil && resp != nil && resp.Status == hitl.DecisionStatusPending
}

func (b *WriteRootCheckpointBroker) lockPathReviewPublish(reviews preparedPathReviews) func() {
	type lockTarget struct {
		gate      approvalstate.AskGate
		gateOrder int
		sessionID string
		key       string
	}
	targets := make([]lockTarget, 0, len(reviews))
	seen := make(map[string]bool, len(reviews))
	for _, r := range reviews {
		if r.gate == nil || r.key == "" {
			continue
		}
		order := 0
		if r.gate == b.ReadRuntime {
			order = 1
		}
		dedup := strings.Join([]string{string(rune('0' + order)), r.invokingSessionID, r.key}, "\x00")
		if seen[dedup] {
			continue
		}
		seen[dedup] = true
		targets = append(targets, lockTarget{gate: r.gate, gateOrder: order, sessionID: r.invokingSessionID, key: r.key})
	}
	slices.SortFunc(targets, func(a, b lockTarget) int {
		if c := cmp.Compare(a.gateOrder, b.gateOrder); c != 0 {
			return c
		}
		if c := cmp.Compare(a.sessionID, b.sessionID); c != 0 {
			return c
		}
		return cmp.Compare(a.key, b.key)
	})
	unlocks := make([]func(), 0, len(targets))
	for _, t := range targets {
		unlocks = append(unlocks, t.gate.LockPublish(t.sessionID, t.key))
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
}

// publishPathReview opens the card, joins the one already open for the same
// path, returns the waitable end of an active unshareable ask, or requests a
// retry when a decision arrived before the publish lock was acquired.
func (b *WriteRootCheckpointBroker) publishPathReview(ctx context.Context, in command.PathRefusalReview, reviews preparedPathReviews, req hitl.CheckpointRequest) (checkpointID string, waitDone <-chan struct{}, retry bool, err error) {
	// Single-path post-refusal reviews without single-use ("Allow once") scope
	// share the exact scope, lifetime, and grant authority of a pre-execution ask
	// for the same normalized key (directory-creation reviews use a distinct
	// "create-directory:" key and stay separate). Serialize publication per key
	// so overlapping asks publish at most one card.
	unlock := b.lockPathReviewPublish(reviews)
	defer unlock()
	var singleReview *preparedPathReview
	if len(reviews) == 1 && reviews[0].gate != nil && reviews[0].key != "" && !planOffersSingleUse(req.ApprovalPlan) {
		singleReview = &reviews[0]
		begin, existing := beginSandboxAsk(ctx, singleReview.gate, b.Checkpoints, singleReview.invokingSessionID, singleReview.key, "")
		switch begin {
		case approvalstate.SandboxAskNoChat:
			return "", nil, false, approvalstate.ErrNoChatSession
		case approvalstate.SandboxAskJoin:
			return existing, nil, false, nil
		case approvalstate.SandboxAskMint, approvalstate.SandboxAskSkipToolCall:
		}
		if tracker, ok := singleReview.gate.(approvalstate.ActiveAskTracker); ok {
			if done := tracker.ActiveAskDone(singleReview.invokingSessionID, singleReview.key); done != nil {
				return "", done, false, nil
			}
		}
	}
	for _, r := range reviews {
		var recheck preparedPathReviews
		authorized, denial := b.checkPathRefusal(ctx, in, r.refusal, recheck.prepare)
		if authorized || denial == isolation.PathDenialPriorUserDeclined || len(recheck) == 0 {
			return "", nil, true, nil
		}
	}
	resp, err := b.Checkpoints.RequestCheckpoint(ctx, req)
	if err != nil || resp == nil || resp.CheckpointID == "" {
		return "", nil, false, err
	}
	if singleReview != nil {
		singleReview.gate.RegisterPending(singleReview.invokingSessionID, singleReview.key, resp.CheckpointID)
	}
	return resp.CheckpointID, nil, false, nil
}

// pendingReviews marks the paths of an open card whose wait ended before an answer.
func pendingReviews(asked []confine.AccessReview) []confine.AccessReview {
	for i := range asked {
		asked[i].Answer = confine.AccessPending
	}
	return asked
}

// answerReviews applies one card's answer to the paths it asked about. A card
// that ended without a person's decision answers none of them.
func answerReviews(asked []confine.AccessReview, answer sandboxAskResolution) []confine.AccessReview {
	for i := range asked {
		switch {
		case answer.Authorized:
			asked[i].Answer = confine.AccessApproved
		case answer.HumanDeclined:
			asked[i].Answer, asked[i].Guidance = confine.AccessDeclined, answer.UserGuidance
		default:
			return nil
		}
	}
	return asked
}
