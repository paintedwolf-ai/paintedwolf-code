package toolexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/pkg/api"
)

// everyQuietLive holds a live quiet for every key.
type everyQuietLive struct{ hitl.ApprovalGate }

func (everyQuietLive) AskQuietLive(string, string) (hitl.AskQuiet, bool) {
	return hitl.AskQuiet{}, true
}

// A quiet approves the current action alone: it answers a card only when that
// lets the action continue, never one that needs an option's permit.
func TestQuietAnswersOnlyCardsTheCurrentActionContinues(t *testing.T) {
	executor := NewExecutor(nil, nil, "")
	executor.Approvals.approvalGate = everyQuietLive{}
	decision := &gate.Decision{Primary: api.GateUnobservedChannel, ReasonKey: string(api.GateUnobservedChannel) + ":unconfined"}
	action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "command", ToolCallID: "call"}}
	for kind, want := range map[hitl.ApprovalSubjectKind]bool{
		hitl.ApprovalSubjectAction:    true,
		hitl.ApprovalSubjectLocalPort: true,
		hitl.ApprovalSubjectSocketSet: false,
		hitl.ApprovalSubjectDirectIP:  false,
	} {
		plan := &hitl.ApprovalPlan{Subject: hitl.ApprovalSubject{Kind: kind}}
		got := executor.Approvals.decisionQuieted("chat", toolApprovalRaise{Action: action, Plan: plan, Decision: decision})
		if got != want {
			t.Errorf("%s card quieted = %v, want %v", kind, got, want)
		}
	}
	if !executor.Approvals.decisionQuieted("chat", toolApprovalRaise{Action: action, Decision: decision}) {
		t.Error("a card without a plan whose every reason is quieted still asks")
	}
}
