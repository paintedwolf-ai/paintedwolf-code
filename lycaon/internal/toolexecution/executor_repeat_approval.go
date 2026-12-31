package toolexecution

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func approvalRepeatSubject(plan *hitl.ApprovalPlan) string {
	if plan == nil || len(plan.Subject.Targets) == 0 {
		return ""
	}
	return strings.TrimSpace(plan.Subject.Targets[0].Label)
}

func approvalReasonKey(decision *gate.Decision) string {
	if decision == nil {
		return ""
	}
	return strings.TrimSpace(decision.ReasonKey)
}

func (e *Approvals) noteRepeatAsk(chat string, in toolApprovalRaise) *hitl.RepeatContext {
	if e == nil || e.gateRepeat == nil {
		return nil
	}
	reasonKey := approvalReasonKey(in.Decision)
	if reasonKey == "" {
		return nil
	}
	snap := e.gateRepeat.NoteAsk(chat, reasonKey, approvalRepeatSubject(in.Plan))
	if snap.Count <= 1 && snap.Asks <= 1 {
		return nil
	}
	return &hitl.RepeatContext{
		ReasonKey:         snap.ReasonKey,
		Count:             snap.Count,
		Asks:              snap.Asks,
		Subjects:          append([]string(nil), snap.Subjects...),
		SubjectsTruncated: snap.SubjectsTruncated,
		SuppressedCount:   snap.Suppressed,
	}
}

func (e *Approvals) noteRepeatSuppressed(chat string, in toolApprovalRaise) {
	if e == nil || e.gateRepeat == nil {
		return
	}
	reasonKey := approvalReasonKey(in.Decision)
	if reasonKey == "" {
		return
	}
	e.gateRepeat.NoteSuppressed(chat, reasonKey, approvalRepeatSubject(in.Plan))
}

// quietOptionsFor mints quiet rungs with this executor's live-quiet callback.
func (e *Approvals) quietOptionsFor(action hitl.ProposedAction, decision *gate.Decision) []hitl.ApprovalOption {
	chat := action.Scope.ChatSession()
	return hitl.QuietOptions(action, decision, nil, func(key string) bool {
		if e == nil || e.approvalGate == nil {
			return false
		}
		_, live := e.approvalGate.AskQuietLive(chat, key)
		return live
	})
}

// decisionQuieted requires quiet coverage for every reason. Standing redaction is checked separately.
func (e *Approvals) decisionQuieted(chat string, in toolApprovalRaise) bool {
	if e == nil || e.approvalGate == nil || in.Decision == nil {
		return false
	}
	if !capabilitiesAreReasons(in) {
		return false
	}
	screen := in.secretScreen()
	if in.SecretScreenHit && screen == nil {
		return false
	}
	if screen != nil && (screen.Contested || len(screen.Recipients) > 1) {
		return false
	}
	quieted := func(key string) bool {
		_, ok := e.approvalGate.AskQuietLive(chat, key)
		return ok
	}
	// The decision cites one rule; every rule that asks needs its own quiet.
	if slices.Contains(in.Decision.Gates(), api.GateUserRule) && slices.ContainsFunc(in.ApprovalMatches, func(match hitl.ApprovalRuleMatch) bool {
		return !quieted(gate.Reason{Gate: api.GateUserRule, Subject: match.Category + ":" + match.Pattern}.Segment())
	}) {
		return false
	}
	return hitl.DecisionFullyQuieted(in.Decision, screen, hitl.GrantKey(in.Action).String(), quieted)
}

func (e *Approvals) noteQuietSuppressed(chat string, in toolApprovalRaise) {
	if e == nil || e.approvalGate == nil || in.Decision == nil {
		return
	}
	for _, subj := range hitl.QuietSubjectsFromDecision(in.Decision, in.secretScreen(), hitl.GrantKey(in.Action).String()) {
		e.approvalGate.NoteAskQuietSuppressed(chat, subj.Key)
	}
}

func (e *Approvals) quietSkipKeys(chat string, in toolApprovalRaise) []string {
	if e == nil || e.approvalGate == nil || in.Decision == nil {
		return nil
	}
	var out []string
	for _, subj := range hitl.QuietSubjectsFromDecision(in.Decision, in.secretScreen(), hitl.GrantKey(in.Action).String()) {
		if _, ok := e.approvalGate.AskQuietLive(chat, subj.Key); ok {
			out = append(out, subj.Key)
		}
	}
	return out
}

func (e *Approvals) SetToolApprovalCoalesce(rt toolapproval.ToolApprovalCoalesce) {
	if e != nil {
		e.approvalCoalesce = rt
	}
}

// joinCoalescedCard joins the open card for this chat and grant key when one
// exists. An ask that names no chat session is refused before any card is
// minted. joined is false when the caller should mint its own card.
func (e *Approvals) joinCoalescedCard(ctx context.Context, in toolApprovalRaise, chat, grantKey, toolCallID string) (*hitl.CheckpointResponse, uint64, bool, error) {
	if e.approvalCoalesce == nil {
		return nil, 0, false, nil
	}
	// A card that settled between Begin and the join answered only the
	// actions it held; the joiner drops the stale entry and retries until it
	// either joins a live card, acquires a mint reservation, or ctx ends.
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, false, err
		}
		begin, existingID, token, err := e.approvalCoalesce.Begin(chat, grantKey)
		if err != nil {
			return nil, 0, false, err
		}
		switch begin {
		case approvalstate.ToolApprovalCoalesceJoin:
			final, err := e.joinOpenCard(ctx, in, chat, grantKey, toolCallID, existingID)
			if !errors.Is(err, hitl.ErrCheckpointNotPending) {
				return final, 0, true, err
			}
			e.approvalCoalesce.ClearPending(chat, grantKey, existingID)
			continue
		case approvalstate.ToolApprovalCoalesceMint:
			return nil, token, false, nil
		}
	}
}

// joinOpenCard registers this call on the open card for its subject and waits
// for the answer; a card that already settled fails with ErrCheckpointNotPending.
func (e *Approvals) joinOpenCard(ctx context.Context, in toolApprovalRaise, chat, grantKey, toolCallID, checkpointID string) (*hitl.CheckpointResponse, error) {
	count := e.approvalCoalesce.NoteJoin(chat, grantKey, toolCallID)
	ids := e.approvalCoalesce.JoinedToolCallIDs(chat, grantKey)
	band, code := e.consequenceForToolApproval(in)
	if err := e.checkpointMgr.PatchPendingToolApprovalJoined(ctx, checkpointID, count, ids, string(band), string(code)); err != nil {
		return nil, err
	}
	e.recordAskSuppressed(ctx, in, authzledger.AskSuppressedCauseJoinedOpenCard)
	defer tools.HoldForApproval(in.Presence, checkpointID)()
	return hitl.WaitForCheckpoint(ctx, e.checkpointMgr, checkpointID)
}

func (e *Approvals) abortCoalescedMint(chat, grantKey string, reservation uint64) {
	if e.approvalCoalesce != nil {
		e.approvalCoalesce.AbortMint(chat, grantKey, reservation)
	}
}

func (e *Approvals) registerCoalescedPending(chat, grantKey string, reservation uint64, checkpointID, toolCallID string) {
	if e.approvalCoalesce != nil {
		e.approvalCoalesce.RegisterPending(chat, grantKey, reservation, checkpointID, toolCallID)
	}
}

// capabilitiesAreReasons reports whether every socket set and direct network
// request on the card is itself one of the decision's reasons. Only then can a
// quiet stand for that capability; a reason such as an unconfined run grants
// none.
func capabilitiesAreReasons(in toolApprovalRaise) bool {
	sockets, direct := hitl.PayloadAs[*hitl.SocketCapability](in.Payload) != nil, hitl.PayloadAs[*hitl.DirectIPCapability](in.Payload) != nil
	if in.Plan != nil {
		for _, target := range in.Plan.Subject.Targets {
			sockets = sockets || target.Kind == api.ApprovalTargetKindSocket
			direct = direct || target.Kind == api.ApprovalTargetKindDirectIP
		}
	}
	channel := string(api.GateUnobservedChannel) + ":"
	socketReason, directReason := false, false
	for _, segment := range in.Decision.ReasonSegments() {
		subject, ok := strings.CutPrefix(segment, channel)
		if !ok {
			continue
		}
		socketReason = socketReason || strings.HasPrefix(subject, gate.UnobservedSocketsPrefix)
		directReason = directReason || subject == gate.EgressDirectIP
	}
	return (!sockets || socketReason) && (!direct || directReason)
}
