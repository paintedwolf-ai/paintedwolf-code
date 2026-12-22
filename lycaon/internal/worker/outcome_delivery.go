package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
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
	Workers                 WorkerTerminalEvents
	Loop                    WorkerLegWakes
	Results                 WorkerResultProjection
	State                   WorkerCycleWakeState
	Closure                 ProgressClosureArm
	Inner                   OutcomeProjection
	Arbiter                 PresentationTxDB
	DurableAdmissionReceipt func(ctx context.Context, parentSessionID, jobID string, isLeg bool) (receiptID string, admitted bool, err error)
	TaskLookup              func(ctx context.Context, jobID string) (*api.WorkerTask, error)
	RecoverDeliver          func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) error
	OnJobRetired            func(ctx context.Context, childSessionID, jobID string)
	OnWorkerWatchTerminal   func(ctx context.Context, parentSessionID, jobID, status, summary string) bool

	inFlightMu sync.Mutex
	inFlight   map[string]struct{}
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
			watchClaimed = b.OnWorkerWatchTerminal(ctx, parentID, jobID, string(api.WorkerSummaryStatusFailed), summary)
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
	if isLeg && b.Loop != nil {
		proceed, claim, release, err := b.arbitrateParentWake(ctx, parentID, jobID, true)
		if err != nil || !proceed {
			return err
		}
		defer release()
		now := time.Now().UTC()
		env := legFinishedEnvelope(task.LegID, now, claim)
		if withEnv, ok := b.Loop.(interface {
			NudgeLegFinishedWithEnvelope(context.Context, string, time.Time, string, anchor.Envelope) *actionoutcome.Ticket
		}); ok {
			_ = withEnv.NudgeLegFinishedWithEnvelope(ctx, parentID, now, task.LegID, env)
		} else {
			b.Loop.NudgeLegFinished(ctx, parentID, now, task.LegID)
		}
		return nil
	}
	if !api.WorkerResultStatusReactable(status) {
		return nil
	}
	if !b.State.ShouldNudge(ctx, parentID, task.ProjectID, jobID) {
		return nil
	}
	proceed, claim, release, err := b.arbitrateParentWake(ctx, parentID, jobID, false)
	if err != nil || !proceed {
		return err
	}
	defer release()
	env := b.Results.EnvelopeForTerminal(ctx, parentID, jobID)
	env.PresentationClaim = claim
	b.Workers.AfterTerminal(
		ctx,
		parentID,
		jobID,
		env,
	)
	return nil
}

func (b *SessionOutcomeBridge) arbitrateParentWake(ctx context.Context, parentID, jobID string, isLeg bool) (bool, *kick.PresentationClaim, func(), error) {
	noop := func() {}
	if b.Arbiter == nil {
		return true, nil, noop, nil
	}
	occTaskID := "worker_terminal:" + strings.TrimSpace(jobID)
	claimID := "worker_outcome:" + strings.TrimSpace(jobID)
	if isLeg {
		occTaskID = "worker_leg:" + strings.TrimSpace(jobID)
		claimID = "worker_leg_outcome:" + strings.TrimSpace(jobID)
	}
	occ := questionledgers.OccurrenceIdentity{Kind: "task", TaskID: occTaskID}
	occKey, err := occ.Key()
	if err != nil {
		return false, nil, noop, err
	}
	claimant := questionledgers.Claimant{
		Kind:      questionledgers.ClaimantAmbient,
		ID:        claimID,
		ReceiptID: claimID,
	}

	// 1. Recover from durable admission evidence if a prior run crashed between
	// admitting the wake and committing MarkPresentedTx.
	if b.DurableAdmissionReceipt != nil {
		durableReceipt, admitted, err := b.DurableAdmissionReceipt(ctx, parentID, jobID, isLeg)
		if err != nil {
			return false, nil, noop, fmt.Errorf("check durable admission for %s: %w", jobID, err)
		}
		if admitted {
			tx, err := b.Arbiter.BeginTx(ctx, nil)
			if err != nil {
				return false, nil, noop, fmt.Errorf("begin durable admission settle tx for %s: %w", jobID, err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := questionledgers.ConfirmDurableAdmissionTx(ctx, tx, occ, parentID, claimant, durableReceipt); err != nil {
				return false, nil, noop, fmt.Errorf("confirm durable admission for %s: %w", jobID, err)
			}
			if err := tx.Commit(); err != nil {
				return false, nil, noop, fmt.Errorf("commit durable admission for %s: %w", jobID, err)
			}
			return false, nil, noop, nil
		}
	}

	// 2. Distinguish concurrent live callbacks (AllowRecovery=false) from a
	// restart after crash-before-admission (AllowRecovery=true, bumping
	// claim_generation to fence out any stale pre-crash owner).
	flightKey := parentID + "|" + occTaskID
	alreadyInFlight := false
	b.inFlightMu.Lock()
	if b.inFlight == nil {
		b.inFlight = make(map[string]struct{})
	}
	if _, ok := b.inFlight[flightKey]; ok {
		alreadyInFlight = true
	} else {
		b.inFlight[flightKey] = struct{}{}
	}
	b.inFlightMu.Unlock()
	releaseFlight := func() {
		if alreadyInFlight {
			return
		}
		b.inFlightMu.Lock()
		delete(b.inFlight, flightKey)
		b.inFlightMu.Unlock()
	}
	claimant.AllowRecovery = !alreadyInFlight

	tx, err := b.Arbiter.BeginTx(ctx, nil)
	if err != nil {
		releaseFlight()
		return false, nil, noop, fmt.Errorf("begin presentation arbitration tx for %s: %w", jobID, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := questionledgers.ArbitratePresentation(ctx, tx, occ, parentID, claimant)
	if err != nil {
		releaseFlight()
		return false, nil, noop, fmt.Errorf("arbitrate presentation for %s: %w", jobID, err)
	}
	if err := tx.Commit(); err != nil {
		releaseFlight()
		return false, nil, noop, fmt.Errorf("commit presentation arbitration for %s: %w", jobID, err)
	}
	if !res.Granted {
		releaseFlight()
		return false, nil, noop, nil
	}
	owner := res.Owner()
	claim := &kick.PresentationClaim{
		ArbitrationID:   res.ArbitrationID,
		OccurrenceKey:   occKey,
		ClaimantKind:    string(owner.Kind),
		ClaimantID:      owner.ID,
		ClaimGeneration: owner.Generation,
	}
	return true, claim, releaseFlight, nil
}

func legFinishedEnvelope(legID string, completedAt time.Time, claim *kick.PresentationClaim) anchor.Envelope {
	id := strings.TrimSpace(legID)
	env := anchor.Envelope{
		Subject:           id,
		PresentationClaim: claim,
	}
	if !completedAt.IsZero() {
		t := completedAt
		env.CompletedAt = &t
	}
	if id != "" {
		env.Vars = map[string]any{"leg_id": id}
	}
	return env
}

// RecoverPresentation recovers an abandoned unadmitted worker_terminal or
// worker_leg reservation through the same outcome owner and envelope builders
// as first delivery. If authoritative task or leg facts are unavailable, it
// returns an error before mutating arbitration or committing any message so
// the claim remains recoverable.
func (b *SessionOutcomeBridge) RecoverPresentation(ctx context.Context, p questionledgers.PendingPresentation) (bool, error) {
	if b == nil {
		return false, nil
	}
	var (
		isLeg     bool
		jobID     string
		occTaskID string
	)
	switch {
	case strings.HasPrefix(p.OccurrenceKey, "task:worker_terminal:"):
		jobID = strings.TrimSpace(strings.TrimPrefix(p.OccurrenceKey, "task:worker_terminal:"))
		occTaskID = "worker_terminal:" + jobID
	case strings.HasPrefix(p.OccurrenceKey, "task:worker_leg:"):
		isLeg = true
		jobID = strings.TrimSpace(strings.TrimPrefix(p.OccurrenceKey, "task:worker_leg:"))
		occTaskID = "worker_leg:" + jobID
	default:
		return false, nil
	}
	if jobID == "" {
		return true, fmt.Errorf("worker recovery: empty job_id in %q", p.OccurrenceKey)
	}
	if b.TaskLookup == nil {
		return true, fmt.Errorf("worker recovery for %s: task lookup unavailable", jobID)
	}
	task, err := b.TaskLookup(ctx, jobID)
	if err != nil {
		return true, fmt.Errorf("worker recovery lookup for %s: %w", jobID, err)
	}
	if task == nil {
		return true, fmt.Errorf("worker recovery lookup for %s: task not found", jobID)
	}
	if isLeg && strings.TrimSpace(task.LegID) == "" {
		return true, fmt.Errorf("worker leg recovery for %s: leg_id unavailable", jobID)
	}
	if b.Arbiter == nil || b.RecoverDeliver == nil {
		return true, fmt.Errorf("worker recovery for %s: arbiter or delivery owner unavailable", jobID)
	}

	tx, err := b.Arbiter.BeginTx(ctx, nil)
	if err != nil {
		return true, fmt.Errorf("begin worker recovery tx for %s: %w", jobID, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := questionledgers.ArbitratePresentation(
		ctx, tx,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: occTaskID},
		p.DestinationSessionID,
		questionledgers.Claimant{
			Kind:          p.ClaimantKind,
			ID:            p.ClaimantID,
			ReceiptID:     p.ReceiptID,
			AllowRecovery: true,
		},
	)
	if err != nil {
		return true, fmt.Errorf("arbitrate worker recovery for %s: %w", jobID, err)
	}
	if err := tx.Commit(); err != nil {
		return true, fmt.Errorf("commit worker recovery for %s: %w", jobID, err)
	}
	if !res.Granted {
		return true, nil
	}
	owner := res.Owner()
	claim := &kick.PresentationClaim{
		ArbitrationID:   res.ArbitrationID,
		OccurrenceKey:   p.OccurrenceKey,
		ClaimantKind:    string(owner.Kind),
		ClaimantID:      owner.ID,
		ClaimGeneration: owner.Generation,
	}
	if isLeg {
		completedAt := time.Now().UTC()
		if task.CompletedAt != nil && !task.CompletedAt.IsZero() {
			completedAt = *task.CompletedAt
		}
		env := legFinishedEnvelope(task.LegID, completedAt, claim)
		if err := b.RecoverDeliver(ctx, p.DestinationSessionID, anchor.LegFinished, env); err != nil {
			return true, fmt.Errorf("deliver recovered worker leg %s: %w", jobID, err)
		}
		return true, nil
	}
	var env anchor.Envelope
	if b.Results != nil {
		env = b.Results.EnvelopeForTerminal(ctx, p.DestinationSessionID, jobID)
	}
	env.Subject = jobID
	env.PresentationClaim = claim
	if err := b.RecoverDeliver(ctx, p.DestinationSessionID, anchor.WorkerTaskFinished, env); err != nil {
		return true, fmt.Errorf("deliver recovered worker terminal %s: %w", jobID, err)
	}
	return true, nil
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
