package loopwake

import (
	"context"
	"fmt"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
)

type preemptionKey struct{}
type waitPreemption struct {
	sessionID, leaseID string
	wake               anchor.ID
}

func (l *WaitSubscriptions) withWaitPreemption(ctx context.Context, sessionID string, pending pendingLoopWake) (context.Context, error) {
	if !isAlwaysWakeInform(pending.inform) && !isAlwaysWakeNudge(pending.wake) {
		return ctx, nil
	}
	store := l.durableWaitStore()
	if store == nil {
		return ctx, nil
	}
	lease, armed, err := store.ForSession(ctx, sessionID)
	if err != nil {
		return ctx, err
	}
	if !armed || lease.WorkerJobID != "" {
		return ctx, nil
	}
	return context.WithValue(ctx, preemptionKey{}, waitPreemption{sessionID, lease.ID, pending.wake}), nil
}

// AdmitWakeTurn retires the specific wait overtaken by a durable host turn.
// A refused or deferred wake never reaches this boundary.
func (l *WaitSubscriptions) AdmitWakeTurn(ctx context.Context, sessionID, turnID string) error {
	p, ok := ctx.Value(preemptionKey{}).(waitPreemption)
	if !ok || p.sessionID != sessionID || turnID == "" {
		return nil
	}
	if l.durableWaitStore() == nil {
		return fmt.Errorf("admitted wait preemption lost its store")
	}
	// The turn goes on whether or not the store can take this now.
	l.end(ctx, &waitEnding{
		lease: awaitstore.Lease{ID: p.leaseID, SessionID: sessionID}, status: "interrupted",
		winner: awaitstore.Condition{Kind: "host_turn", Outcome: awaitstore.OutcomeInterrupted, Code: string(p.wake), Handle: turnID},
		settled: func(ctx context.Context, answer waitAnswer) {
			if answer.won {
				l.Waits.breakSleep(ctx, sessionID, string(p.wake), true)
			}
		},
	})
	return nil
}
