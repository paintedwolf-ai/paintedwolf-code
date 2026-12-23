package loopwake

import (
	"context"
	"database/sql"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/pkg/api"
)

// PresentationClaims keeps the claims wakes carry.
type PresentationClaims interface {
	kick.PresentationClaims
	// DeliveryFailed frees the claims of kicks whose turn could not open.
	DeliveryFailed(sessionID string)
}

// wakePresentation is a wake's claim on presenting one finished task. Every
// copy of the wake shares it, and it closes once: with the kick or wait that
// takes the claim on, or when the session no longer needs the fact.
type wakePresentation struct {
	claim  kick.PresentationClaim
	closed atomic.Bool
}

func newWakePresentation(claim *kick.PresentationClaim) *wakePresentation {
	if claim == nil || strings.TrimSpace(claim.ArbitrationID) == "" {
		return nil
	}
	return &wakePresentation{claim: *claim}
}

func (p *wakePresentation) open() bool { return p != nil && !p.closed.Load() }

// passOn records that something else now carries the claim. It reports false
// when another copy of the wake already closed it.
func (p *wakePresentation) passOn() bool {
	return p == nil || p.closed.CompareAndSwap(false, true)
}

// SetPresentationClaims installs the keeper of the claims wakes carry.
func (l *Nudges) SetPresentationClaims(claims PresentationClaims) { l.claims.Store(&claims) }

func (l *Nudges) presentationClaims() PresentationClaims {
	if claims := l.claims.Load(); claims != nil {
		return *claims
	}
	return nil
}

// HoldsPresentation reports whether a wake waiting for the session still
// carries the arbitration's claim.
func (l *Nudges) HoldsPresentation(sessionID, arbitrationID string) bool {
	if l == nil {
		return false
	}
	value, ok := l.pendingQueues.Load(strings.TrimSpace(sessionID))
	return ok && value.(*sessionNudgeQueue).holdsPresentation(arbitrationID)
}

func (q *sessionNudgeQueue) holdsPresentation(arbitrationID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, wakes := range [][]pendingLoopWake{q.nudges, q.deferred} {
		for _, wake := range wakes {
			if wake.presentation.open() && wake.presentation.claim.ArbitrationID == arbitrationID {
				return true
			}
		}
	}
	return false
}

// retirePresentation closes the claim of a wake whose fact the session no
// longer needs.
func (l *Nudges) retirePresentation(sessionID string, pending pendingLoopWake) {
	if pending.presentation == nil || !pending.presentation.passOn() {
		return
	}
	if claims := l.presentationClaims(); claims != nil {
		claims.Retire(sessionID, pending.presentation.claim)
	}
}

// endPresentation closes the claim of a wake dropped with its queue. A stopped,
// rewound or closed session retires it; anything else delivers it again.
func (l *Nudges) endPresentation(sessionID string, pending pendingLoopWake, reason api.WakeReason) {
	switch reason {
	case api.WakeReasonUserStopped, api.WakeReasonRewound, api.WakeReasonSessionClosed:
		l.retirePresentation(sessionID, pending)
	default:
		if pending.presentation != nil && pending.presentation.passOn() {
			if claims := l.presentationClaims(); claims != nil {
				claims.Release()
			}
		}
	}
}

// keepPresentation runs when a wake has had its attempt. A claim the wake
// still carries, and no queue will bring back, goes to the session's next turn
// as a kick, so a wake that was held or refused does not lose its fact.
func (l *Nudges) keepPresentation(ctx context.Context, sessionID string, pending pendingLoopWake) {
	if !pending.presentation.open() {
		return
	}
	q := pending.queue
	if q == nil {
		q = l.sessionPendingQueue(sessionID)
	}
	if q.holdsPresentation(pending.presentation.claim.ArbitrationID) {
		return
	}
	if reason := q.closedFor(); reason != "" {
		l.endPresentation(sessionID, pending, reason)
		return
	}
	queueInform := l.loopDeps().QueueInform
	if queueInform == nil || pending.inform == "" || !pending.presentation.passOn() {
		return
	}
	env := pending.env
	env.Subject = kickDedupLegID(pending.inform, pending.legID, pending.completingJobID)
	queueInform(ctx, sessionID, pending.inform, env)
}

func (q *sessionNudgeQueue) closedFor() api.WakeReason {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.closed
}

// promptRefused frees the kicks of a session whose turn did not open.
func (l *Nudges) promptRefused(sessionID string) {
	if claims := l.presentationClaims(); claims != nil {
		claims.DeliveryFailed(sessionID)
	}
}

// settleWithLease settles the wake's claim in the transaction that resolves
// its wait: the wait's end is then what tells the session, across restarts.
func (l *Nudges) settleWithLease(ctx context.Context, sessionID, leaseID string, pending pendingLoopWake) func(*sql.Tx) error {
	claims := l.presentationClaims()
	if claims == nil || !pending.presentation.open() {
		return nil
	}
	return func(tx *sql.Tx) error {
		return claims.SettleTx(ctx, tx, sessionID, pending.presentation.claim, "wait_lease:"+leaseID)
	}
}
