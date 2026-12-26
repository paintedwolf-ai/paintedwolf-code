package workerops

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// RoundCheck describes how Instruct validates the worker's current round
// against the turn's observed roster snapshot under the worker lock.
type RoundCheck uint8

const (
	// RoundCheckUnreadable (zero value) fails closed when the turn's worker
	// roster was not observed or could not be read.
	RoundCheckUnreadable RoundCheck = iota
	// RoundCheckExact requires ExpectedRound (0 for a roundless worker) to be
	// the worker's live round, or to lead to it through rounds settlement
	// admitted. A round another instruction started refuses.
	RoundCheckExact
	// RoundCheckAbsent rejects a worker that was not present when the turn was compiled.
	RoundCheckAbsent
)

// StaleRoundReason identifies why round revalidation rejected an instruction.
type StaleRoundReason string

const (
	StaleRoundChanged    StaleRoundReason = "round_changed"
	StaleRoundUnobserved StaleRoundReason = "worker_unobserved"
	StaleRoundUnreadable StaleRoundReason = "roster_unreadable"
)

// StaleRoundError reports that a worker's live round did not match the turn's
// observed roster snapshot under the worker lock.
type StaleRoundError struct {
	Worker        string
	Reason        StaleRoundReason
	ExpectedRound int64
	ActualRound   int64
}

func (e *StaleRoundError) Error() string {
	switch e.Reason {
	case StaleRoundUnreadable:
		return fmt.Sprintf("worker %s cannot be instructed: turn worker roster was unreadable (actual round %d)", e.Worker, e.ActualRound)
	case StaleRoundUnobserved:
		return fmt.Sprintf("worker %s was not observed when this turn was compiled (actual round %d)", e.Worker, e.ActualRound)
	default:
		return fmt.Sprintf("worker %s is on round %d, expected round %d", e.Worker, e.ActualRound, e.ExpectedRound)
	}
}

func (s *Service) validateObservedRound(ctx context.Context, snap Snapshot, in Instruction) error {
	var actual int64
	if latest, ok := snap.Latest(); ok {
		actual = latest.Ordinal
	}
	switch in.RoundCheck {
	case RoundCheckExact:
		return staleRound(snap.Worker.Name, s.Reader.Records.CheckObservedRound(ctx, snap.Worker.ID, in.ExpectedRound))
	case RoundCheckAbsent:
		return &StaleRoundError{Worker: snap.Worker.Name, Reason: StaleRoundUnobserved, ActualRound: actual}
	default:
		// Zero value (RoundCheckUnreadable) and unknown enum values fail closed.
		return &StaleRoundError{Worker: snap.Worker.Name, Reason: StaleRoundUnreadable, ActualRound: actual}
	}
}

// staleRound names the worker on a refusal the records store raised.
func staleRound(worker string, err error) error {
	var moved *workerrecords.RoundMovedError
	if errors.As(err, &moved) {
		return &StaleRoundError{Worker: worker, Reason: StaleRoundChanged, ExpectedRound: moved.Observed, ActualRound: moved.Live}
	}
	return err
}

// AffordanceScope binds derived worker controls to the active intent and
// assignment so settled, directly resolved, or superseded workers never keep
// adding derived controls into later turns.
type AffordanceScope struct {
	// ActiveIntentSince is the timestamp of the current visible user intent.
	// Settled workers whose latest round settled before ActiveIntentSince
	// belong to a prior intent unless referenced by ActiveIntentJobIDs or
	// ResumedAssignment.
	ActiveIntentSince time.Time
	// ActiveIntentJobIDs names worker job IDs observed in the active intent.
	ActiveIntentJobIDs []string
	// HasPlan is true when the session has a progress plan with rows.
	HasPlan bool
	// HasPendingPlan is true when the progress plan still has pending rows.
	// When HasPlan && !HasPendingPlan, all plan obligations are terminal
	// (including direct resolution or descoping of earlier partials).
	HasPendingPlan bool
	// ResumedAssignment is true when continuing a resumed assignment with
	// reusable workers across a turn boundary.
	ResumedAssignment bool
}

// SessionAffordances summarizes transient worker-control tools justified by a
// coordinator session's current workers, plus the latest observed round ordinal
// per non-closed worker for invocation-time round revalidation.
type SessionAffordances struct {
	InstructWorker bool
	WorkerHistory  bool
	Wait           bool
	AnswerDecision bool
	WorkerCancel   bool
	// ObservedRounds maps each non-closed worker name to its latest observed
	// round ordinal when this snapshot was taken.
	ObservedRounds map[string]int64
}

// ToolNames returns the sorted tool names justified by these affordances.
func (a SessionAffordances) ToolNames() []string {
	var names []string
	if a.AnswerDecision {
		names = append(names, "answer_decision")
	}
	if a.InstructWorker {
		names = append(names, "instruct_worker")
	}
	if a.Wait {
		names = append(names, "wait")
	}
	if a.WorkerCancel {
		names = append(names, "worker_cancel")
	}
	if a.WorkerHistory {
		names = append(names, "worker_history")
	}
	return names
}

// SessionAffordances derives transient worker-control affordances and observed
// worker round ordinals for actor's coordinator session from scoped
// workerstate operation sets.
func (r Reader) SessionAffordances(ctx context.Context, actor workerrecords.Actor, scope AffordanceScope) (SessionAffordances, error) {
	if r.Records == nil {
		return SessionAffordances{}, nil
	}
	workers, err := r.Records.Workers(ctx, actor)
	if err != nil {
		return SessionAffordances{}, err
	}
	var aff SessionAffordances
	aff.ObservedRounds = make(map[string]int64, len(workers))
	for _, w := range workers {
		snap, err := r.ReadBounded(ctx, actor, w, 0)
		if err != nil {
			return SessionAffordances{}, err
		}
		if snap.View.State == workerstate.Closed {
			if snap.Facts.OpenChanges && snap.View.Admits(workerstate.OpHistory) {
				aff.WorkerHistory = true
			}
			continue
		}
		var ordinal int64
		if latest, ok := snap.Latest(); ok {
			ordinal = latest.Ordinal
		}
		aff.ObservedRounds[w.Name] = ordinal
		if snap.View.Admits(workerstate.OpAnswer) {
			aff.AnswerDecision = true
			if snap.View.Admits(workerstate.OpHistory) {
				aff.WorkerHistory = true
			}
		}
		if snap.View.Admits(workerstate.OpCancel) || snap.View.Admits(workerstate.OpWithdraw) {
			aff.WorkerCancel = true
			if snap.View.Admits(workerstate.OpHistory) {
				aff.WorkerHistory = true
			}
		}
		if snap.View.State == workerstate.Working || snap.View.State == workerstate.Asking {
			aff.Wait = true
		}
		open, err := r.workerHasOpenWork(ctx, snap, scope)
		if err != nil {
			return SessionAffordances{}, err
		}
		if open {
			if snap.View.Admits(workerstate.OpInstruct) {
				aff.InstructWorker = true
			}
			if snap.View.Admits(workerstate.OpHistory) {
				aff.WorkerHistory = true
			}
		}
	}
	return aff, nil
}

func (r Reader) workerHasOpenWork(ctx context.Context, snap Snapshot, scope AffordanceScope) (bool, error) {
	switch snap.View.State {
	case workerstate.Working, workerstate.Delivered:
		return true, nil
	case workerstate.Planned, workerstate.Waiting, workerstate.Asking, workerstate.Recovering, workerstate.Closed:
		return false, nil
	case workerstate.Failed, workerstate.Idle:
		// The host asks the coordinator to act on this worker, whatever the
		// current request is about.
		if latest, ok := snap.Latest(); ok {
			fact, err := r.roundFact(ctx, snap.Worker, snap.Dispositions, latest)
			if err != nil {
				return false, err
			}
			if len(workeroutcomes.WorkersNeedingCoordinator([]workeroutcomes.WorkerRoundFact{fact})) > 0 {
				return true, nil
			}
		}
		// A terminal plan with zero pending rows settles earlier partials/failures
		// (resolved directly or descoped) so stale workers do not linger.
		if scope.HasPlan && !scope.HasPendingPlan {
			return false, nil
		}
		if active, err := r.workerInActiveScope(ctx, snap, scope); err != nil || !active {
			return false, err
		}
		if scope.HasPlan {
			return scope.HasPendingPlan, nil
		}
		// Plan-free continuation: preserve acknowledged partial/blocked, failed
		// round without report, or an explicitly resumed assignment.
		if snap.View.State == workerstate.Failed || scope.ResumedAssignment {
			return true, nil
		}
		if snap.Facts.OpenChanges {
			return true, nil
		}
		if res, ok := snap.LatestResult(); ok {
			job, _, err := r.readJob(ctx, res.JobID)
			if err != nil {
				return false, err
			}
			switch api.WorkerTaskLegStatus(job) {
			case "partial", "blocked":
				return true, nil
			}
		}
	}
	return false, nil
}

// workerInActiveScope reports whether a settled worker belongs to the active
// user intent based on explicit active-intent job provenance or creation/settle
// timestamp. An empty scope never confers authority on settled workers, and
// ResumedAssignment never bypasses per-worker scoping.
func (r Reader) workerInActiveScope(ctx context.Context, snap Snapshot, scope AffordanceScope) (bool, error) {
	latest, ok := snap.Latest()
	if !ok {
		return false, nil
	}
	if len(scope.ActiveIntentJobIDs) > 0 {
		if slices.Contains(scope.ActiveIntentJobIDs, strings.TrimSpace(latest.JobID)) {
			return true, nil
		}
		if res, hasRes := snap.LatestResult(); hasRes && slices.Contains(scope.ActiveIntentJobIDs, strings.TrimSpace(res.JobID)) {
			return true, nil
		}
		return false, nil
	}
	if !scope.ActiveIntentSince.IsZero() {
		job, found, err := r.readJob(ctx, latest.JobID)
		if err != nil {
			return false, err
		}
		if found && !job.CreatedAt.IsZero() {
			return !job.CreatedAt.Before(scope.ActiveIntentSince), nil
		}
		if settledAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(latest.SettledAt)); err == nil {
			return !settledAt.Before(scope.ActiveIntentSince), nil
		}
	}
	return false, nil
}
