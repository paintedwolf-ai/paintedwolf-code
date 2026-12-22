package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// PresentationTxDB provides transactional access to presentation_arbitrations.
type PresentationTxDB interface {
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

// SessionOutcomeBridge wakes the session loop after a worker completes or fails.
type SessionOutcomeBridge struct {
	Workers               WorkerTerminalEvents
	Loop                  WorkerLegWakes
	Results               WorkerResultProjection
	State                 WorkerCycleWakeState
	Closure               ProgressClosureArm
	Inner                 OutcomeProjection
	Arbiter               PresentationTxDB
	OnJobRetired          func(ctx context.Context, childSessionID, jobID string)
	OnWorkerWatchTerminal func(ctx context.Context, parentSessionID, jobID, status, summary string) bool
}

// OnWorkerComplete projects the result before waking its parent.
func (b *SessionOutcomeBridge) OnWorkerComplete(ctx context.Context, jobID string, result api.WorkerResult) error {
	if b.Results == nil {
		if b.Inner == nil {
			return nil
		}
		return b.Inner.OnWorkerComplete(ctx, jobID, result)
	}
	task, ok := b.Results.TaskByID(jobID)
	parentID := strings.TrimSpace(task.ParentSessionID)
	status := strings.TrimSpace(result.Status)
	var errs []error
	if ok && parentID != "" {
		projectedStatus, err := b.Results.ProjectResult(ctx, task, result)
		if err != nil {
			return fmt.Errorf("project worker result: %w", err)
		} else if strings.TrimSpace(projectedStatus) != "" {
			status = projectedStatus
		}
		if err := b.Results.RecordTerminalProof(ctx, parentID, jobID, status); err != nil {
			return fmt.Errorf("record worker terminal proof: %w", err)
		}
	}
	if b.Inner != nil {
		if err := b.Inner.OnWorkerComplete(ctx, jobID, result); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 || !ok || parentID == "" {
		return errors.Join(errs...)
	}
	if status != string(api.WorkerSummaryStatusNeedsDecision) && b.OnJobRetired != nil {
		b.OnJobRetired(ctx, task.ChildSessionID, jobID)
	}
	watchClaimed := false
	if b.OnWorkerWatchTerminal != nil {
		watchClaimed = b.OnWorkerWatchTerminal(ctx, parentID, jobID, status, result.Summary)
	}
	if !watchClaimed || strings.TrimSpace(task.LegID) != "" || strings.TrimSpace(task.DelegationID) != "" {
		b.scheduleParentWake(ctx, task, jobID, status)
	}
	return errors.Join(errs...)
}

// OnWorkerFailed applies the same projection-before-wake ordering.
func (b *SessionOutcomeBridge) OnWorkerFailed(ctx context.Context, jobID string, err error) error {
	var errs []error
	if b.Results == nil {
		if b.Inner == nil {
			return nil
		}
		return b.Inner.OnWorkerFailed(ctx, jobID, err)
	}
	task, ok := b.Results.TaskByID(jobID)
	if !ok {
		return errors.Join(errs...)
	}
	parentID := strings.TrimSpace(task.ParentSessionID)
	if parentID == "" {
		return errors.Join(errs...)
	}
	if projectErr := b.Results.ProjectFailure(ctx, task, err); projectErr != nil {
		return fmt.Errorf("project worker failure: %w", projectErr)
	}
	if proofErr := b.Results.RecordTerminalProof(ctx, parentID, jobID, string(api.WorkerSummaryStatusFailed)); proofErr != nil {
		return fmt.Errorf("record worker failure proof: %w", proofErr)
	}
	if b.Inner != nil {
		if innerErr := b.Inner.OnWorkerFailed(ctx, jobID, err); innerErr != nil {
			errs = append(errs, innerErr)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if b.OnJobRetired != nil {
		b.OnJobRetired(ctx, task.ChildSessionID, jobID)
	}
	// Explicit cancellation does not wake the coordinator.
	if !errors.Is(err, context.Canceled) {
		summary := ""
		if err != nil {
			summary = err.Error()
		}
		watchClaimed := false
		if b.OnWorkerWatchTerminal != nil {
			watchClaimed = b.OnWorkerWatchTerminal(ctx, parentID, jobID, string(api.WorkerSummaryStatusFailed), summary)
		}
		if !watchClaimed || strings.TrimSpace(task.LegID) != "" || strings.TrimSpace(task.DelegationID) != "" {
			b.scheduleParentWake(ctx, task, jobID, string(api.WorkerSummaryStatusFailed))
		}
	}
	return errors.Join(errs...)
}

// OnOutcomeDelivered releases parent deferrals after the queue acknowledgement is visible.
func (b *SessionOutcomeBridge) OnOutcomeDelivered(ctx context.Context, task api.WorkerTask) {
	if b.Workers != nil && strings.TrimSpace(task.ParentSessionID) != "" {
		b.Workers.Terminal(ctx, task.ParentSessionID, task.ID)
	}
}

func (b *SessionOutcomeBridge) scheduleParentWake(ctx context.Context, task workeroutcomes.SummaryInput, jobID, status string) {
	parentID := strings.TrimSpace(task.ParentSessionID)
	if parentID == "" || b.Workers == nil {
		return
	}
	if api.WorkerSummaryLegSucceeded(api.WorkerSummaryStatus(status)) {
		b.Closure.Arm(ctx, parentID, jobID)
	}
	isLeg := strings.TrimSpace(task.LegID) != "" || strings.TrimSpace(task.DelegationID) != ""
	if isLeg && b.Loop != nil {
		proceed, ack := b.arbitrateParentWake(ctx, parentID, jobID, true)
		if !proceed {
			return
		}
		b.Loop.NudgeLegFinished(ctx, parentID, time.Now().UTC(), task.LegID)
		ack()
		return
	}
	if !api.WorkerResultStatusReactable(status) {
		return
	}
	if !b.State.ShouldNudge(ctx, parentID, task.ProjectID, jobID) {
		return
	}
	proceed, ack := b.arbitrateParentWake(ctx, parentID, jobID, false)
	if !proceed {
		return
	}
	b.Workers.AfterTerminal(
		ctx,
		parentID,
		jobID,
		b.Results.EnvelopeForTerminal(ctx, parentID, jobID),
	)
	ack()
}

func (b *SessionOutcomeBridge) arbitrateParentWake(ctx context.Context, parentID, jobID string, isLeg bool) (bool, func()) {
	if b.Arbiter == nil {
		return true, func() {}
	}
	occTaskID := "worker_terminal:" + strings.TrimSpace(jobID)
	claimID := "worker_outcome:" + strings.TrimSpace(jobID)
	if isLeg {
		occTaskID = "worker_leg:" + strings.TrimSpace(jobID)
		claimID = "worker_leg_outcome:" + strings.TrimSpace(jobID)
	}
	tx, err := b.Arbiter.BeginTx(ctx, nil)
	if err != nil {
		return true, func() {}
	}
	defer func() { _ = tx.Rollback() }()
	res, err := questionledgers.ArbitratePresentation(
		ctx,
		tx,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: occTaskID},
		parentID,
		questionledgers.Claimant{
			Kind:      questionledgers.ClaimantAmbient,
			ID:        claimID,
			ReceiptID: claimID,
		},
	)
	if err != nil {
		return true, func() {}
	}
	if err := tx.Commit(); err != nil {
		return true, func() {}
	}
	if !res.Granted {
		return false, func() {}
	}
	arbID := res.ArbitrationID
	return true, func() {
		ackTx, ackErr := b.Arbiter.BeginTx(ctx, nil)
		if ackErr != nil {
			return
		}
		defer func() { _ = ackTx.Rollback() }()
		if err := questionledgers.MarkPresentedTx(ctx, ackTx, arbID, claimID); err != nil {
			return
		}
		_ = ackTx.Commit()
	}
}

type WorkerTerminalEvents interface {
	Terminal(context.Context, string, string)
	AfterTerminal(context.Context, string, string, anchor.Envelope)
}
type WorkerLegWakes interface {
	NudgeLegFinished(context.Context, string, time.Time, string)
}

type WorkerCycleWakeState interface {
	ShouldNudge(context.Context, string, string, string) bool
}
type WorkerResultProjection interface {
	TaskByID(string) (workeroutcomes.SummaryInput, bool)
	ProjectResult(context.Context, workeroutcomes.SummaryInput, api.WorkerResult) (string, error)
	ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error
	RecordTerminalProof(context.Context, string, string, string) error
	EnvelopeForTerminal(context.Context, string, string) anchor.Envelope
}
type ProgressClosureArm interface {
	Arm(context.Context, string, string)
}

// deliverPendingOutcomes retries unacknowledged side effects independently.
func (p *LocalWorkerPoller) deliverPendingOutcomes(ctx context.Context) error {
	if p.Queue == nil || p.Tasks == nil {
		return nil
	}
	tasks, err := p.Tasks.ListPendingOutcomes(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for i := range tasks {
		if err := p.deliverOutcome(ctx, tasks[i]); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// committedResult is the result a settled job delivers. A stored result
// without a declared status, or no stored result, settles under the rule
// Complete applies, so delivery neither guesses a status nor retries forever.
func committedResult(stored *api.WorkerResult) api.WorkerResult {
	var result api.WorkerResult
	if stored != nil {
		result = *stored
	}
	if _, declared := result.DeclaredStatus(); !declared {
		return undeclaredStatusResult(result)
	}
	return result
}

// deliverOutcome projects and acknowledges a committed outcome.
func (p *LocalWorkerPoller) deliverOutcome(ctx context.Context, task api.WorkerTask) error {
	// A peer must observe earlier delivery acknowledgements before evaluating the cycle.
	key := task.ParentSessionID
	if key == "" {
		key = task.ID
	}
	lock := p.outcomeLocks.Acquire(key)
	lock.Lock()
	defer lock.Unlock()

	if p.Outcomes == nil {
		return errors.New("outcome recorder required")
	}
	switch task.Status {
	case api.WorkerStatusComplete, api.WorkerStatusHeld:
		if err := p.Outcomes.OnWorkerComplete(ctx, task.ID, committedResult(task.Result)); err != nil {
			return fmt.Errorf("deliver completion for %s: %w", task.ID, err)
		}
	case api.WorkerStatusFailed:
		if err := p.Outcomes.OnWorkerFailed(ctx, task.ID, errors.New(strings.TrimSpace(task.Error))); err != nil {
			return fmt.Errorf("deliver failure for %s: %w", task.ID, err)
		}
	case api.WorkerStatusCanceled:
		result := api.WorkerResult{Status: string(api.WorkerSummaryStatusCanceled), Response: "canceled"}
		if task.Result != nil {
			result = *task.Result
			result.Status = string(api.WorkerSummaryStatusCanceled)
		}
		if err := p.Outcomes.OnWorkerComplete(ctx, task.ID, result); err != nil {
			return fmt.Errorf("deliver cancellation for %s: %w", task.ID, err)
		}
	default:
		return nil
	}
	if err := p.Queue.MarkOutcomeDelivered(ctx, task.ID); err != nil {
		return fmt.Errorf("acknowledge outcome for %s: %w", task.ID, err)
	}
	p.Outcomes.OnOutcomeDelivered(ctx, task)
	return nil
}
