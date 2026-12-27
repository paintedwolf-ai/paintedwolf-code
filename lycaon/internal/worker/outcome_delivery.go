package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// SessionOutcomeBridge wakes the session loop after a worker completes or fails.
type SessionOutcomeBridge struct {
	Workers               WorkerTerminalEvents
	Loop                  WorkerLegWakes
	Results               WorkerResultProjection
	State                 WorkerCycleWakeState
	Closure               ProgressClosureArm
	Inner                 OutcomeProjection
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
	if api.WorkerSummaryStatus(status) != api.WorkerSummaryStatusNeedsDecision && b.OnJobRetired != nil {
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
	if api.WorkerSummaryStatus(status).IsSucceeded() {
		b.Closure.Arm(ctx, parentID, jobID)
	}
	if (strings.TrimSpace(task.LegID) != "" || strings.TrimSpace(task.DelegationID) != "") && b.Loop != nil {
		b.Loop.NudgeLegFinished(ctx, parentID, time.Now().UTC(), task.LegID)
		return
	}
	if !api.WorkerResultStatusReactable(status) {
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
		if err := p.deliverOutcome(ctx, tasks[i].ID); err != nil {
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
func (p *LocalWorkerPoller) deliverOutcome(ctx context.Context, jobID string) error {
	if p.Tasks == nil {
		return errors.New("worker task store required")
	}
	if p.Outcomes == nil {
		return errors.New("outcome recorder required")
	}
	// A peer must observe earlier delivery acknowledgements before evaluating the cycle.
	key, found, err := p.outcomeLockKey(ctx, jobID)
	if err != nil {
		return fmt.Errorf("read worker outcome lock key for %s: %w", jobID, err)
	}
	if !found {
		return nil
	}
	lock := p.outcomeLocks.Acquire(key)
	lock.Lock()
	defer lock.Unlock()

	task, pending, err := p.Tasks.ReadPendingOutcome(ctx, jobID)
	if err != nil {
		return fmt.Errorf("read pending outcome for %s: %w", jobID, err)
	}
	if !pending || task == nil {
		return nil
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
	case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting:
		return nil
	default:
		return fmt.Errorf("deliver outcome for %s: unknown worker status %q", task.ID, task.Status)
	}
	if err := p.Queue.MarkOutcomeDelivered(ctx, task.ID); err != nil {
		return fmt.Errorf("acknowledge outcome for %s: %w", task.ID, err)
	}
	p.Outcomes.OnOutcomeDelivered(ctx, *task)
	return nil
}

func (p *LocalWorkerPoller) outcomeLockKey(ctx context.Context, jobID string) (string, bool, error) {
	task, found, err := p.Tasks.ReadTask(ctx, jobID)
	if err != nil || !found || task == nil {
		return "", false, err
	}
	if task.ParentSessionID != "" {
		return task.ParentSessionID, true, nil
	}
	return jobID, true, nil
}
