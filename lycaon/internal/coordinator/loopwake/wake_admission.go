package loopwake

import (
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/pkg/api"
)

func (pending pendingLoopWake) actionableInput(sessionID string) HostWakeActionableInput {
	return HostWakeActionableInput{
		SessionID: sessionID, RaisedAt: pending.raisedAt, Wake: pending.wake, Inform: pending.inform,
		CompletingJobID: pending.completingJobID, Env: pending.env, PostTurnDrain: pending.postTurnDrain, ReceiptID: pending.receiptID, Owed: pending.owed,
	}
}

// WorkflowBackstop reports whether this wake retries workflow state without an independent external fact.
// Subscribed wait results use a separate delivery path.
func (in HostWakeActionableInput) WorkflowBackstop() bool {
	if in.CompletingJobID != "" || in.Env.HasWorkerDecision() {
		return false
	}
	return (in.Wake == anchor.WaitTimerFired && (in.Inform == "" || in.Inform == anchor.WaitTimerFired)) ||
		(in.Wake == anchor.PhaseAdvanced && (in.Inform == "" || in.Inform == anchor.PhaseAdvanced))
}

func (p pendingLoopWake) recordPolicySkip(reason api.WakeReason) {
	state := api.WakeStateSkipped
	if reason == api.WakeReasonStaleBatch || reason == api.WakeReasonLookupFailed {
		state = api.WakeStateDropped
	}
	p.ticket.Record(state, reason, "", "")
}

// recordLeaseRefusal notes a wake whose wait had already ended.
func (p pendingLoopWake) recordLeaseRefusal() {
	p.ticket.Record(api.WakeStateDropped, api.WakeReasonTurnSettled, "", "")
}
