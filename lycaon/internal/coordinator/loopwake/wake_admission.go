package loopwake

import "github.com/lycaon/lycaon/internal/coordinator/anchor"

func (pending pendingLoopWake) actionableInput(sessionID string) HostWakeActionableInput {
	return HostWakeActionableInput{
		SessionID: sessionID, RaisedAt: pending.raisedAt, Wake: pending.wake, Inform: pending.inform,
		CompletingJobID: pending.completingJobID, Env: pending.env, PostTurnDrain: pending.postTurnDrain,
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
