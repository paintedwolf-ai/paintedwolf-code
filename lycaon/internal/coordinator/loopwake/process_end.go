package loopwake

import (
	"context"
	"strings"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
)

// EndProcessWait gives the end of a background handle to the wait that holds
// the session, and reports whether that wait took it. After an error nothing is
// decided: the caller still holds the end and asks again.
func (l *Nudges) EndProcessWait(ctx context.Context, sessionID, handle string, env anchor.Envelope) (taken bool, err error) {
	finish, open := l.lifetimes.enter(sessionID)
	if !open {
		return false, nil
	}
	defer finish()
	lease, holds, err := l.Subscriptions.sessionWait(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if holds {
		return l.Subscriptions.endProcessWait(ctx, lease, handle, env)
	}
	// A session can also sleep on a handle without a stored wait.
	if !l.Waits.sleepsUnstored(sessionID) || !l.Waits.SessionSleepingOnProcess(sessionID, handle) {
		return false, nil
	}
	l.NudgeProcessFinished(ctx, sessionID, handle, env)
	return true, nil
}

func (l *WaitSubscriptions) endProcessWait(ctx context.Context, lease awaitstore.Lease, handle string, env anchor.Envelope) (bool, error) {
	if !conditionsMatchHandle(lease.Conditions, WaitTriggerProcessDone, handle) {
		return false, nil
	}
	winner := awaitstore.Condition{
		Kind: string(WaitTriggerProcessDone), Handles: []string{strings.TrimSpace(handle)}, Outcome: awaitstore.OutcomeSatisfied,
		Report: processWakeReport(ctx, anchor.ProcessFinished, env),
	}
	won, err := l.endFor(ctx, lease, winner)
	if won {
		l.resumeResolvedLease(ctx, lease, winner)
	}
	return won, err
}

// recoverProcessWait ends a wait on any command that was found after a restart
// while no command runs: with the first command that ended while it waited, or
// without one, because the restart ended them.
func (l *WaitSubscriptions) recoverProcessWait(ctx context.Context, lease awaitstore.Lease) {
	ending := &waitEnding{
		lease: lease, status: "resolved", recovered: true,
		winner: awaitstore.Condition{Kind: string(WaitTriggerProcessDone), Outcome: awaitstore.OutcomeUnavailable},
	}
	if endedSince := l.loopDeps().ProcessEndedSince; endedSince != nil {
		ending.read = func(ctx context.Context) (awaitstore.Condition, error) {
			handle, report, ended, err := endedSince(ctx, lease.SessionID, lease.ArmedAt)
			if err != nil || !ended {
				return ending.winner, err
			}
			return awaitstore.Condition{
				Kind: string(WaitTriggerProcessDone), Handles: []string{handle}, Outcome: awaitstore.OutcomeSatisfied, Report: report,
			}, nil
		}
	}
	ending.settled = func(ctx context.Context, answer waitAnswer) {
		if answer.won && ending.status == "resolved" {
			l.resumeResolvedLease(ctx, answer.lease, ending.winner)
		}
	}
	l.end(ctx, ending)
}
