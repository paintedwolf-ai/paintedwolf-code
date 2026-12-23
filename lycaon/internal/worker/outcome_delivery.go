package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// SessionOutcomeBridge wakes the session loop after a worker completes or fails.
type SessionOutcomeBridge struct {
	Workers WorkerTerminalEvents
	Loop    WorkerLegWakes
	Results WorkerResultProjection
	State   WorkerCycleWakeState
	Closure ProgressClosureArm
	Inner   OutcomeProjection
	// Presentations claims each wake once per parent, across restarts.
	Presentations         *questionledgers.TaskPresenter
	TaskLookup            func(ctx context.Context, jobID string) (*api.WorkerTask, error)
	OnJobRetired          func(ctx context.Context, childSessionID, jobID string)
	OnWorkerWatchTerminal func(ctx context.Context, parentSessionID, jobID, completionID, status, summary string) bool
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
		watchClaimed = b.OnWorkerWatchTerminal(ctx, parentID, jobID, questionledgers.WorkerCompletionID(jobID, task.CompletedAt), status, result.Summary)
	}
	if !watchClaimed || strings.TrimSpace(task.LegID) != "" || strings.TrimSpace(task.DelegationID) != "" {
		if err := b.scheduleParentWake(ctx, task, jobID, status); err != nil {
			errs = append(errs, err)
		}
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
			watchClaimed = b.OnWorkerWatchTerminal(ctx, parentID, jobID, questionledgers.WorkerCompletionID(jobID, task.CompletedAt), string(api.WorkerSummaryStatusFailed), summary)
		}
		if !watchClaimed || strings.TrimSpace(task.LegID) != "" || strings.TrimSpace(task.DelegationID) != "" {
			if wakeErr := b.scheduleParentWake(ctx, task, jobID, string(api.WorkerSummaryStatusFailed)); wakeErr != nil {
				errs = append(errs, wakeErr)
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

func (b *SessionOutcomeBridge) scheduleParentWake(ctx context.Context, task workeroutcomes.SummaryInput, jobID, status string) error {
	parentID := strings.TrimSpace(task.ParentSessionID)
	if parentID == "" || b.Workers == nil {
		return nil
	}
	if api.WorkerSummaryLegSucceeded(api.WorkerSummaryStatus(status)) {
		b.Closure.Arm(ctx, parentID, jobID)
	}
	isLeg := strings.TrimSpace(task.LegID) != "" || strings.TrimSpace(task.DelegationID) != ""
	completionID := questionledgers.WorkerCompletionID(jobID, task.CompletedAt)
	if isLeg && b.Loop != nil {
		return b.presentFirst(ctx, questionledgers.TaskPresentationWorkerLeg, completionID, parentID, func(claim *kick.PresentationClaim) {
			b.wakeForLeg(ctx, parentID, task.LegID, task.CompletedAt, claim)
		})
	}
	if !api.WorkerResultStatusReactable(status) {
		return nil
	}
	if !b.State.ShouldNudge(ctx, parentID, task.ProjectID, jobID) {
		return nil
	}
	return b.presentFirst(ctx, questionledgers.TaskPresentationWorkerTerminal, completionID, parentID, func(claim *kick.PresentationClaim) {
		b.wakeForTerminal(ctx, parentID, jobID, claim)
	})
}

// presentFirst wakes the parent when this delivery wins the task's claim.
func (b *SessionOutcomeBridge) presentFirst(ctx context.Context, kind questionledgers.TaskPresentationKind, completionID, parentID string, wake func(*kick.PresentationClaim)) error {
	if b.Presentations == nil {
		wake(nil)
		return nil
	}
	reserved, done, err := b.Presentations.Claim(ctx, kind, completionID, parentID)
	if err != nil {
		return fmt.Errorf("worker presentation for %s: %w", completionID, err)
	}
	if reserved == nil {
		return nil
	}
	defer done()
	wake(kick.PresentationClaimFromReserved(*reserved))
	return nil
}

func (b *SessionOutcomeBridge) wakeForTerminal(ctx context.Context, parentID, jobID string, claim *kick.PresentationClaim) {
	env := b.Results.EnvelopeForTerminal(ctx, parentID, jobID)
	env.PresentationClaim = claim
	b.Workers.AfterTerminal(ctx, parentID, jobID, env)
}

func (b *SessionOutcomeBridge) wakeForLeg(ctx context.Context, parentID, legID string, completedAt *time.Time, claim *kick.PresentationClaim) {
	_ = b.Loop.NudgeLegFinished(ctx, parentID, legID, legFinishedEnvelope(legID, completedAt, claim))
}

// legFinishedEnvelope names the leg so a recall for omitted detail can address it.
func legFinishedEnvelope(legID string, completedAt *time.Time, claim *kick.PresentationClaim) anchor.Envelope {
	id := strings.TrimSpace(legID)
	env := anchor.Envelope{Subject: id, CompletedAt: completedAt, PresentationClaim: claim}
	if id != "" {
		env.Vars = map[string]any{"leg_id": id}
	}
	return env
}

// RedeliverPresentation delivers an outstanding worker completion through first
// delivery's own wake. A task that cannot be read, or is not the reserved one,
// leaves the reservation as it was. A completion the job has since left behind
// closes without a wake.
func (b *SessionOutcomeBridge) RedeliverPresentation(ctx context.Context, p questionledgers.PendingPresentation) (bool, error) {
	kind, completionID, _, ok := questionledgers.ParseTaskOccurrenceKey(p.OccurrenceKey)
	if b == nil || !ok || (kind != questionledgers.TaskPresentationWorkerTerminal && kind != questionledgers.TaskPresentationWorkerLeg) {
		return false, nil
	}
	jobID := kind.TaskID(completionID)
	task, err := b.reservedTask(ctx, jobID, p.DestinationSessionID)
	if err != nil {
		return true, fmt.Errorf("worker recovery for %s: %w", completionID, err)
	}
	if task.CompletedAt == nil || questionledgers.WorkerCompletionID(jobID, task.CompletedAt) != completionID {
		owner := questionledgers.PresentationOwner{Kind: p.ClaimantKind, ID: p.ClaimantID, Generation: p.ClaimGeneration}
		return true, b.Presentations.Retire(ctx, p.ArbitrationID, owner, "completion_superseded")
	}
	reserved, done, err := b.Presentations.Reclaim(ctx, p)
	if err != nil {
		return true, fmt.Errorf("worker recovery arbitration for %s: %w", completionID, err)
	}
	if reserved == nil {
		return true, nil
	}
	defer done()
	claim := kick.PresentationClaimFromReserved(*reserved)
	if kind == questionledgers.TaskPresentationWorkerLeg {
		b.wakeForLeg(ctx, p.DestinationSessionID, task.LegID, task.CompletedAt, claim)
	} else {
		b.wakeForTerminal(ctx, p.DestinationSessionID, jobID, claim)
	}
	return true, nil
}

func (b *SessionOutcomeBridge) reservedTask(ctx context.Context, jobID, parentID string) (*api.WorkerTask, error) {
	if b.TaskLookup == nil || b.Results == nil || b.Workers == nil || b.Loop == nil {
		return nil, errors.New("task or wake owner unavailable")
	}
	task, err := b.TaskLookup(ctx, jobID)
	switch {
	case err != nil:
		return nil, err
	case task == nil:
		return nil, errors.New("task not found")
	case strings.TrimSpace(task.ID) != jobID:
		return nil, fmt.Errorf("task mismatch: got %q", task.ID)
	case strings.TrimSpace(task.ParentSessionID) != strings.TrimSpace(parentID):
		return nil, fmt.Errorf("parent mismatch: got %q, want %q", task.ParentSessionID, parentID)
	}
	return task, nil
}

type WorkerTerminalEvents interface {
	Terminal(context.Context, string, string)
	AfterTerminal(context.Context, string, string, anchor.Envelope)
}
type WorkerLegWakes interface {
	NudgeLegFinished(ctx context.Context, parentID, legID string, env anchor.Envelope) *actionoutcome.Ticket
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
