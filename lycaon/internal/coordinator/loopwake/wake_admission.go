package loopwake

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// observeCompletion reads whether jobID still owes the coordinator a wake and
// which attempt owes it.
func (l *WaitSubscriptions) observeCompletion(ctx context.Context, sessionID, jobID string) (workeroutcomes.CompletionObservation, error) {
	jobID = strings.TrimSpace(jobID)
	if l == nil || jobID == "" {
		return workeroutcomes.CompletionObservation{Owed: true}, nil
	}
	observe := l.loopDeps().ObserveCompletion
	if observe == nil {
		return workeroutcomes.CompletionObservation{Owed: true}, nil
	}
	return observe(ctx, sessionID, jobID)
}

func (l *WaitSubscriptions) completionOwed(ctx context.Context, sessionID, jobID string) (bool, error) {
	observation, err := l.observeCompletion(ctx, sessionID, jobID)
	return observation.Owed, err
}

// checkWorkerCompletion evaluates live completion obligation for a
// worker-finished wake. Non-worker-finished wakes return (true, nil).
func (l *WaitSubscriptions) checkWorkerCompletion(ctx context.Context, sessionID string, wake anchor.ID, completingJobID string) (bool, error) {
	if wake != anchor.WorkerTaskFinished || strings.TrimSpace(completingJobID) == "" {
		return true, nil
	}
	return l.completionOwed(ctx, sessionID, completingJobID)
}

func (pending pendingLoopWake) actionableInput(sessionID string) HostWakeActionableInput {
	return HostWakeActionableInput{
		SessionID: sessionID, RaisedAt: pending.raisedAt, Wake: pending.wake, Inform: pending.inform,
		CompletingJobID: pending.completingJobID, Env: pending.env, PostTurnDrain: pending.postTurnDrain,
		AfterApprovalCancel: pending.afterApprovalCancel,
	}
}

// WorkflowBackstop reports whether this wake retries workflow state without an independent external fact.
// Subscribed wait results use a separate delivery path.
func (in HostWakeActionableInput) WorkflowBackstop() bool {
	if in.AfterApprovalCancel || in.CompletingJobID != "" || in.Env.HasWorkerDecision() {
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
