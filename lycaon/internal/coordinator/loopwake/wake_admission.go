package loopwake

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/pkg/api"
)

// completionOwed asks the live completion predicate whether jobID still owes
// the coordinator a wake at admission time. Nil defaults to owed.
func (l *WaitSubscriptions) completionOwed(ctx context.Context, sessionID, jobID string) bool {
	jobID = strings.TrimSpace(jobID)
	if l == nil || jobID == "" {
		return true
	}
	fn := l.loopDeps().CompletionOwed
	if fn == nil {
		return true
	}
	return fn(ctx, sessionID, jobID)
}

// staleWorkerCompletion reports whether a worker-finished wake names a job
// whose completion is no longer owed at wake admission time.
func (l *WaitSubscriptions) staleWorkerCompletion(ctx context.Context, sessionID string, wake anchor.ID, completingJobID string) bool {
	if wake != anchor.WorkerTaskFinished || strings.TrimSpace(completingJobID) == "" {
		return false
	}
	return !l.completionOwed(ctx, sessionID, completingJobID)
}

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

func (p pendingLoopWake) recordPolicySkip(reason api.WakeReason) {
	state := api.WakeStateSkipped
	if reason == api.WakeReasonStaleBatch || reason == api.WakeReasonLookupFailed {
		state = api.WakeStateDropped
	}
	p.ticket.Record(state, reason, "", "")
}

func (p pendingLoopWake) recordLeaseRefusal(err error) {
	reason := api.WakeReasonTurnSettled
	if err != nil {
		reason = api.WakeReasonLookupFailed
	}
	p.ticket.Record(api.WakeStateDropped, reason, "", "")
}
