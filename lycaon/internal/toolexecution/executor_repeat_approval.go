package toolexecution

import (
	"strings"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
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
	return hitl.DecisionFullyQuieted(in.Decision, screen, hitl.GrantKey(in.Action), func(key string) bool {
		_, ok := e.approvalGate.AskQuietLive(chat, key)
		return ok
	})
}

func (e *Approvals) noteQuietSuppressed(chat string, in toolApprovalRaise) {
	if e == nil || e.approvalGate == nil || in.Decision == nil {
		return
	}
	for _, subj := range hitl.QuietSubjectsFromDecision(in.Decision, in.secretScreen(), hitl.GrantKey(in.Action)) {
		e.approvalGate.NoteAskQuietSuppressed(chat, subj.Key)
	}
}

func (e *Approvals) quietSkipKeys(chat string, in toolApprovalRaise) []string {
	if e == nil || e.approvalGate == nil || in.Decision == nil {
		return nil
	}
	var out []string
	for _, subj := range hitl.QuietSubjectsFromDecision(in.Decision, in.secretScreen(), hitl.GrantKey(in.Action)) {
		if _, ok := e.approvalGate.AskQuietLive(chat, subj.Key); ok {
			out = append(out, subj.Key)
		}
	}
	return out
}

// capabilitiesAreReasons reports whether every socket set and direct network
// request on the card is itself one of the decision's reasons. Only then can a
// quiet stand for that capability; a reason such as an unconfined run grants
// none.
func capabilitiesAreReasons(in toolApprovalRaise) bool {
	sockets, direct := hitl.PayloadAs[*hitl.SocketCapability](in.Payload) != nil, hitl.PayloadAs[*hitl.DirectIPCapability](in.Payload) != nil
	if in.Plan != nil {
		for _, target := range in.Plan.Subject.Targets {
			sockets = sockets || target.Kind == "socket"
			direct = direct || target.Kind == "direct_ip"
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
