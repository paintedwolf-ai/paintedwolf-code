package loopwake

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// UnbegunTurnError reports a host turn that did not begin although nothing
// refused it: its state could not be read or stored. The turn is still owed.
type UnbegunTurnError struct {
	// ReceiptID names the stored receipt that owes the turn, if there is one.
	ReceiptID string
	Cause     error
}

func (e *UnbegunTurnError) Error() string { return "the host turn did not begin: " + e.Cause.Error() }
func (e *UnbegunTurnError) Unwrap() error { return e.Cause }

// UnbegunTurn returns what kept a host turn from beginning. An error that says
// why the turn is no longer wanted is returned as it is.
func UnbegunTurn(receiptID string, err error) error {
	if err == nil {
		return nil
	}
	if _, refused := turnRefusal(err); refused {
		return err
	}
	var unbegun *UnbegunTurnError
	if errors.As(err, &unbegun) {
		if unbegun.ReceiptID != "" || receiptID == "" {
			return err
		}
		err = unbegun.Cause
	}
	return &UnbegunTurnError{ReceiptID: receiptID, Cause: err}
}

// turnRefusal reports the stated reason for which err refuses a host turn.
func turnRefusal(err error) (api.WakeReason, bool) {
	switch {
	case passes(err):
		return "", false
	case errors.Is(err, store.ErrSessionNotFound):
		return api.WakeReasonSessionMissing, true
	case errors.Is(err, lifecycle.ErrStopping):
		return api.WakeReasonUserStopped, true
	case errors.Is(err, context.Canceled):
		return api.WakeReasonTurnSettled, true
	case errors.Is(err, runstate.ErrNoActiveRun):
		return api.WakeReasonNoActiveRun, true
	}
	if _, ended := runstate.IsNotRunnable(err); ended {
		return api.WakeReasonNoActiveRun, true
	}
	if _, coded := noticeerr.CodeOf(err); coded {
		return api.WakeReasonPolicyDenied, true
	}
	return "", false
}

// passes reports a state that ends by itself, after which the turn can begin.
func passes(err error) bool {
	return errors.Is(err, store.ErrSettlementPending) || errors.Is(err, project.ErrMutationInProgress)
}

// endWithoutTurn ends a wake that raised no turn. A turn that began has ended
// its wake already.
func endWithoutTurn(ticket *actionoutcome.Ticket, err error) {
	reason := api.WakeReasonTurnSettled
	if err != nil {
		var refused bool
		if reason, refused = turnRefusal(err); !refused {
			reason = api.WakeReasonLookupFailed
		}
	}
	ticket.RefuseBeforeAdmission(reason)
}

// holdReceipt keeps a stored receipt whose turn did not begin until it can.
func (l *Nudges) holdReceipt(ctx context.Context, sessionID string, ticket *actionoutcome.Ticket, unbegun *UnbegunTurnError) {
	l.holdUnread(ctx, sessionID, pendingLoopWake{wake: anchor.LoopWake, ticket: ticket, receiptID: unbegun.ReceiptID}, unbegun.Cause)
}

// holdWaitReceipt is holdReceipt for the turn that delivers an ended wait.
func (l *Nudges) holdWaitReceipt(ctx context.Context, sessionID string, winner *waitWinner, unbegun *UnbegunTurnError) {
	ctx = actionoutcome.IndependentWork(ctx)
	ticket := l.outcomes.For(sessionID).Receive(ctx, sessionID, l.nextSequence(), string(anchor.LoopWake))
	l.holdReceipt(ctx, sessionID, ticket.Supplied(winner.LeaseID, &winner.handoff), unbegun)
}
