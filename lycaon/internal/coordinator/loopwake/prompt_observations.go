package loopwake

import (
	"context"
	"log/slog"
	"sync"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
)

func (l *PromptObservations) ObservePrompt(ctx context.Context, sessionID string) func(inject.CoordinatorTurnFrame) error {
	seq := l.Nudges.nextSequence()
	turn := actionoutcome.CurrentTurn(ctx)
	leaseID := actionoutcome.CurrentLeaseID(ctx)
	return func(frame inject.CoordinatorTurnFrame) error {
		obs := observedWorkflow{sequence: seq, turn: turn}
		if !frame.AnsweringUnderHost {
			entryID := frame.WorkflowEntryID
			if entryID <= 0 {
				entryID = frame.WorkflowRevision
			}
			if l.AcknowledgePhaseEntry != nil && frame.RunContext.RunID != "" && frame.WorkflowEntryID > 0 {
				if err := l.AcknowledgePhaseEntry(context.WithoutCancel(ctx), frame.RunContext.RunID, frame.WorkflowEntryID, frame.RunContext.CurrentPhase); err != nil {
					slog.WarnContext(ctx, "acknowledge workflow phase entry wake",
						"component", loopLogComponent,
						"session_id", sessionID,
						"run_id", frame.RunContext.RunID,
						"entry_id", frame.WorkflowEntryID,
						"phase", frame.RunContext.CurrentPhase,
						"error", err)
					return err
				}
			}
			obs.runID = frame.RunContext.RunID
			obs.entryID = entryID
		}
		l.promptWorkflow.Store(sessionID, obs)
		if l.Deliveries != nil && leaseID != "" {
			l.Deliveries.observeBatchResumeForLease(sessionID, leaseID, frame.ObservedWorkerResults, frame.BatchWakeCount)
		}
		slog.DebugContext(ctx, "prompt wake observation",
			"component", loopLogComponent,
			"session_id", sessionID,
			"sequence", seq,
			"run_id", obs.runID,
			"workflow_entry_id", obs.entryID,
			"answering_under_host", frame.AnsweringUnderHost)
		return nil
	}
}
func (l *PromptObservations) wakeConsumed(ctx context.Context, sessionID string, pending pendingLoopWake) bool {
	// Only the message that closes a row consumes an owed result.
	if pending.owed {
		return false
	}
	if _, ready := l.Deliveries.waitWinner(sessionID); ready {
		return false
	}
	// Subscribed waits require result delivery.
	if l.Subscriptions.matchesActiveWait(ctx, sessionID, pending) {
		return false
	}
	// Deferred guidance remains pending until queued.
	if pending.inform != "" && !pending.informHandled {
		return false
	}
	// Board facts do not replace queued guidance.
	inform := pending.inform
	if inform == "" {
		inform = pending.wake
	}
	if l.Nudges.kickStillQueued(sessionID, inform) {
		return false
	}
	value, ok := l.promptWorkflow.Load(sessionID)
	if !ok {
		return false
	}
	seen := value.(observedWorkflow)
	consumed := pending.seq < seen.sequence
	if pending.wake == anchor.PhaseAdvanced && pending.runID != "" && pending.entryID > 0 {
		consumed = seen.runID == pending.runID && seen.entryID >= pending.entryID
	}
	if consumed {
		pending.ticket.Consumed(seen.turn)
	}
	return consumed
}

type PromptObservations struct {
	promptWorkflow        sync.Map
	Nudges                *Nudges
	Deliveries            *WaitDeliveries
	Subscriptions         *WaitSubscriptions
	AcknowledgePhaseEntry func(ctx context.Context, runID string, entryID int64, phase string) error
}
