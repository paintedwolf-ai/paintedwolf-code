package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// SessionOutcomeBridge wakes the session loop after a worker completes or fails.
type SessionOutcomeBridge struct {
	Workers      WorkerTerminalEvents
	Loop         WorkerLegWakes
	Results      WorkerResultProjection
	State        WorkerCycleWakeState
	Closure      ProgressClosureArm
	Inner        OutcomeProjection
	OnJobSettled func(ctx context.Context, childSessionID, jobID string) error
	// OnWorkerWatchTerminal reports whether a watch tells the parent. On an
	// error that is open, and the outcome stays to be delivered.
	OnWorkerWatchTerminal func(ctx context.Context, parentSessionID, jobID, status, summary string) (bool, error)
}

// OnWorkerComplete projects the result before waking its parent.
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
	watchClaimed := false
	if !standing.CarriesOn() {
		if watchClaimed, err = b.watchesTell(ctx, parentID, jobID, status, result.Summary); err != nil {
			return err
		}
	}
	if !standing.StartsCoordinatorTurn() {
		return errors.Join(errs...)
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
	// Explicit cancellation does not wake the coordinator.
	if !errors.Is(err, context.Canceled) {
		summary := ""
		if err != nil {
			summary = err.Error()
		}
		watchClaimed, watchErr := b.watchesTell(ctx, parentID, jobID, string(api.WorkerSummaryStatusFailed), summary)
		if watchErr != nil {
			return watchErr
		}
		if !watchClaimed || strings.TrimSpace(task.LegID) != "" || strings.TrimSpace(task.DelegationID) != "" {
			b.scheduleParentWake(ctx, task, jobID, string(api.WorkerSummaryStatusFailed))
		}
	}
	return errors.Join(errs...)
}

func (b *SessionOutcomeBridge) watchesTell(ctx context.Context, parentID, jobID, status, summary string) (bool, error) {
	if b.OnWorkerWatchTerminal == nil {
		return false, nil
	}
	told, err := b.OnWorkerWatchTerminal(ctx, parentID, jobID, status, summary)
	if err != nil {
		return false, fmt.Errorf("tell the watches on worker %s: %w", jobID, err)
	}
	return told, nil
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
	standing := task.Standing(status)
	if !standing.StartsCoordinatorTurn() {
		return
	}
	if api.WorkerSummaryStatus(status).IsSucceeded() {
		b.Closure.Arm(ctx, parentID, jobID)
	}
	if (strings.TrimSpace(task.LegID) != "" || strings.TrimSpace(task.DelegationID) != "") && b.Loop != nil {
		resultID := strings.TrimSpace(task.ResultHandle)
		if resultID == "" {
			resultID = strings.TrimSpace(jobID)
		}
		b.Loop.NudgeLegFinished(
			ctx,
			parentID,
			time.Now().UTC(),
			task.LegID,
			task.Round,
			resultID,
			standing == workeroutcomes.StandingComplete,
		)
		return
	}
	if !b.State.ShouldNudge(ctx, parentID, task.ProjectID, jobID) {
		return
	}
	env := b.Results.EnvelopeForTerminal(ctx, parentID, jobID)
	env.WorkerAttempt = task.Attempt
	b.Workers.AfterTerminal(ctx, parentID, jobID, env)
}

type WorkerTerminalEvents interface {
	Terminal(context.Context, string, string)
	AfterTerminal(context.Context, string, string, anchor.Envelope)
}
type WorkerLegWakes interface {
	NudgeLegFinished(ctx context.Context, parentID string, completedAt time.Time, legID string, round int, resultID string, legFinished bool)
}

type WorkerCycleWakeState interface {
	ShouldNudge(context.Context, string, string, string) bool
}
type WorkerResultProjection interface {
	TaskByID(context.Context, string) (workeroutcomes.SummaryInput, bool, error)
	ProjectResult(context.Context, workeroutcomes.SummaryInput, api.WorkerResult) (string, error)
	ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error
	RecordTerminalProof(context.Context, string, string, string) error
	EnvelopeForTerminal(context.Context, string, string) anchor.Envelope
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
	for _, cause := range joined.Unwrap() {
		var outcome unreadOutcome
		if errors.As(cause, &outcome) && db.IsDamaged(outcome.cause) {
			p.damaged.LeaveOut(ctx, outcome.jobID, "a worker's result cannot be read and is left out until its job is repaired",
				"job_id", outcome.jobID, "error", outcome.cause)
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

type pendingOutcomeReader interface {
	GetPendingOutcome(ctx context.Context, jobID string) (PendingOutcome, bool, error)
}

type conditionalOutcomeMarker interface {
	MarkOutcomeDeliveredFor(ctx context.Context, jobID string, kind OutcomeKind, outcomeID string) (bool, error)
}

// pendingOutcomeUnderLock re-reads the job's current undelivered outcome under
// the parent outcome lock so delivery never acts on a stale listing snapshot.
func pendingOutcomeUnderLock(ctx context.Context, tasks WorkerTasks, fallback api.WorkerTask) (PendingOutcome, bool, error) {
	if reader, ok := tasks.(pendingOutcomeReader); ok && reader != nil {
		return reader.GetPendingOutcome(ctx, fallback.ID)
	}
	pending, err := tasks.ListPendingOutcomes(ctx)
	if err != nil {
		return PendingOutcome{}, false, err
	}
	for i := range pending {
		if pending[i].ID == fallback.ID {
			kind := OutcomeKindResult
			if pending[i].Status == api.WorkerStatusHeld && pending[i].HoldReason == string(workerstate.HeldForDecision) {
				kind = OutcomeKindDecision
			}
			return PendingOutcome{Task: pending[i], Kind: kind}, true, nil
		}
	}
	return PendingOutcome{}, false, nil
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
	pending, ok, err := pendingOutcomeUnderLock(ctx, d.tasks, task)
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
	if marker, ok := d.queue.(conditionalOutcomeMarker); ok && marker != nil && pending.ID != "" {
		marked, err := marker.MarkOutcomeDeliveredFor(ctx, current.ID, pending.Kind, pending.ID)
		if err != nil {
			return fmt.Errorf("acknowledge outcome for %s: %w", current.ID, err)
		}
		if !marked {
			return nil
		}
	} else {
		if err := d.queue.MarkOutcomeDelivered(ctx, current.ID); err != nil {
			return fmt.Errorf("acknowledge outcome for %s: %w", current.ID, err)
		}
	}
	d.recorder.OnOutcomeDelivered(ctx, current)
	return nil
}
