package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// SessionOutcomeBridge projects a settled job for its parent session. The
// transaction that settled the job already recorded that the parent is owed
// its result; the parent's turn follows the acknowledgement.
type SessionOutcomeBridge struct {
	Workers      WorkerTerminalEvents
	Results      WorkerResultProjection
	Closure      ProgressClosureArm
	Inner        OutcomeProjection
	OnJobSettled func(ctx context.Context, childSessionID, jobID string) error
	// OnWorkerWatchTerminal tells the parent's watches. After an error the
	// outcome stays to be delivered.
	OnWorkerWatchTerminal func(ctx context.Context, parentSessionID, jobID, status, summary string) error
}

// OnWorkerComplete projects the result for its parent.
func (b *SessionOutcomeBridge) OnWorkerComplete(ctx context.Context, jobID string, result api.WorkerResult) error {
	if b.Results == nil {
		if b.Inner == nil {
			return nil
		}
		return b.Inner.OnWorkerComplete(ctx, jobID, result)
	}
	task, ok, err := b.Results.TaskByID(ctx, jobID)
	if err != nil {
		return err
	}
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
	if api.WorkerSummaryStatus(status) != api.WorkerSummaryStatusNeedsDecision && b.OnJobSettled != nil {
		if err := b.OnJobSettled(ctx, task.ChildSessionID, jobID); err != nil {
			return fmt.Errorf("settle worker watches for %s: %w", jobID, err)
		}
	}
	task.Report = workercompletion.ReportFromWire(result.CompletionReport)
	if task.NextRound == 0 && result.NextRound > 0 {
		task.NextRound = result.NextRound
	}
	if task.NextRefused == "" && result.NextRefused != "" {
		task.NextRefused = result.NextRefused
	}
	task.Provenance = result.Provenance
	standing := task.Standing(status)
	if b.OnWorkerWatchTerminal != nil && !standing.CarriesOn() {
		if err := b.OnWorkerWatchTerminal(ctx, parentID, jobID, status, result.Summary); err != nil {
			return fmt.Errorf("tell the watches on worker %s: %w", jobID, err)
		}
	}
	if !standing.StartsCoordinatorTurn() {
		return errors.Join(errs...)
	}
	b.armClosure(ctx, parentID, jobID, status)
	return errors.Join(errs...)
}

// OnWorkerFailed projects a failure for its parent.
func (b *SessionOutcomeBridge) OnWorkerFailed(ctx context.Context, jobID string, err error) error {
	var errs []error
	if b.Results == nil {
		if b.Inner == nil {
			return nil
		}
		return b.Inner.OnWorkerFailed(ctx, jobID, err)
	}
	task, ok, readErr := b.Results.TaskByID(ctx, jobID)
	if readErr != nil {
		return readErr
	}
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
	if b.OnJobSettled != nil {
		if settleErr := b.OnJobSettled(ctx, task.ChildSessionID, jobID); settleErr != nil {
			return fmt.Errorf("settle worker watches for %s: %w", jobID, settleErr)
		}
	}
	if !errors.Is(err, context.Canceled) {
		summary := ""
		if err != nil {
			summary = err.Error()
		}
		if b.OnWorkerWatchTerminal != nil {
			if err := b.OnWorkerWatchTerminal(ctx, parentID, jobID, string(api.WorkerSummaryStatusFailed), summary); err != nil {
				return fmt.Errorf("tell the watches on worker %s: %w", jobID, err)
			}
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

func (b *SessionOutcomeBridge) armClosure(ctx context.Context, parentID, jobID, status string) {
	if b.Closure != nil && api.WorkerSummaryStatus(status).IsSucceeded() {
		b.Closure.Arm(ctx, parentID, jobID)
	}
}

type WorkerTerminalEvents interface {
	Terminal(context.Context, string, string)
}
type WorkerResultProjection interface {
	TaskByID(context.Context, string) (workeroutcomes.SummaryInput, bool, error)
	ProjectResult(context.Context, workeroutcomes.SummaryInput, api.WorkerResult) (string, error)
	ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error
	RecordTerminalProof(context.Context, string, string, string) error
}
type ProgressClosureArm interface {
	Arm(context.Context, string, string)
}

// OutcomeDelivery hands each committed worker outcome to its coordinator and
// acknowledges it. A worker's next round starts only after its earlier outcome
// is acknowledged here.
type OutcomeDelivery struct {
	queue    WorkerQueue
	tasks    WorkerTasks
	recorder OutcomeRecorder
	parents  promptstate.MutexRegistry
	damaged  db.DamagedRows
}

// NewOutcomeDelivery delivers queue's committed outcomes to recorder.
func NewOutcomeDelivery(queue WorkerQueue, tasks WorkerTasks, recorder OutcomeRecorder) *OutcomeDelivery {
	return &OutcomeDelivery{queue: queue, tasks: tasks, recorder: recorder}
}

// DeliverPending delivers every outcome not yet acknowledged. One that fails
// stays pending and does not hold back the others.
func (d *OutcomeDelivery) DeliverPending(ctx context.Context) error {
	if d.queue == nil || d.tasks == nil {
		return nil
	}
	tasks, err := d.tasks.ListPendingOutcomes(ctx)
	failures := []error{d.leaveOutDamaged(ctx, err)}
	for i := range tasks {
		d.damaged.Read(tasks[i].ID)
		if err := d.deliver(ctx, tasks[i]); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// deliverCommitted delivers outcomes as they commit, until ctx ends.
func (d *OutcomeDelivery) deliverCommitted(ctx context.Context, committed <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-committed:
			if err := d.DeliverPending(ctx); err != nil && ctx.Err() == nil {
				workerPollerLog.Warn("worker outcome delivery failed", "error", err)
			}
		}
	}
}

// leaveOutDamaged takes the damaged jobs out of what kept outcomes from being
// read. The rest is asked for again with the next pass.
func (d *OutcomeDelivery) leaveOutDamaged(ctx context.Context, err error) error {
	var unread unreadOutcomesError
	if !errors.As(err, &unread) {
		return err
	}
	var unanswered []error
	for _, outcome := range unread {
		if !db.IsDamaged(outcome.cause) {
			unanswered = append(unanswered, outcome)
			continue
		}
		d.damaged.LeaveOut(ctx, outcome.jobID, "a worker's result cannot be read and is left out until its job is repaired",
			"job_id", outcome.jobID, "error", outcome.cause)
	}
	return errors.Join(unanswered...)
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

// deliver projects and acknowledges a committed outcome.
func (d *OutcomeDelivery) deliver(ctx context.Context, task api.WorkerTask) error {
	// A peer must observe earlier delivery acknowledgements before evaluating the cycle.
	key := task.ParentSessionID
	if key == "" {
		key = task.ID
	}
	lock := d.parents.Acquire(key)
	lock.Lock()
	defer lock.Unlock()

	if d.recorder == nil {
		return errors.New("outcome recorder required")
	}
	pending, ok, err := d.tasks.GetPendingOutcome(ctx, task.ID)
	if err != nil {
		return fmt.Errorf("check outcome delivery for %s: %w", task.ID, err)
	}
	if !ok {
		return nil
	}
	current := pending.Task
	switch current.Status {
	case api.WorkerStatusComplete, api.WorkerStatusHeld:
		if err := d.recorder.OnWorkerComplete(ctx, current.ID, committedResult(current.Result)); err != nil {
			return fmt.Errorf("deliver completion for %s: %w", current.ID, err)
		}
	case api.WorkerStatusFailed:
		if err := d.recorder.OnWorkerFailed(ctx, current.ID, errors.New(strings.TrimSpace(current.Error))); err != nil {
			return fmt.Errorf("deliver failure for %s: %w", current.ID, err)
		}
	case api.WorkerStatusCanceled:
		result := api.WorkerResult{Status: string(api.WorkerSummaryStatusCanceled), Response: "canceled"}
		if current.Result != nil {
			result = *current.Result
			result.Status = string(api.WorkerSummaryStatusCanceled)
		}
		if err := d.recorder.OnWorkerComplete(ctx, current.ID, result); err != nil {
			return fmt.Errorf("deliver cancellation for %s: %w", current.ID, err)
		}
	case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting:
		return nil
	default:
		return fmt.Errorf("deliver outcome for %s: unknown worker status %q", current.ID, current.Status)
	}
	marked, err := d.queue.MarkOutcomeDeliveredFor(ctx, current.ID, pending.Kind, pending.ID)
	if err != nil {
		return fmt.Errorf("acknowledge outcome for %s: %w", current.ID, err)
	}
	if !marked {
		return nil
	}
	d.recorder.OnOutcomeDelivered(ctx, current)
	return nil
}
