package workerops

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// StaleRoundError reports that a worker moved to a newer round than the
// instruction targeted.
type StaleRoundError struct {
	Worker        string
	ExpectedRound int64
	ActualRound   int64
}

func (e *StaleRoundError) Error() string {
	return fmt.Sprintf("worker %s is on round %d, expected round %d", e.Worker, e.ActualRound, e.ExpectedRound)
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
	ActiveIntentJobIDs map[string]bool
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
	for _, w := range workers {
		snap, err := r.ReadBounded(ctx, actor, w, 0)
		if err != nil {
			return SessionAffordances{}, err
		}
		if snap.View.State == workerstate.Closed {
			continue
		}
		if latest, ok := snap.Latest(); ok && latest.Ordinal > 0 {
			if aff.ObservedRounds == nil {
				aff.ObservedRounds = make(map[string]int64)
			}
			aff.ObservedRounds[w.Name] = latest.Ordinal
		}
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
		if r.workerHasOpenWork(snap, scope) {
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

func (r Reader) workerHasOpenWork(snap Snapshot, scope AffordanceScope) bool {
	switch snap.View.State {
	case workerstate.Working, workerstate.Delivered:
		return true
	case workerstate.Failed, workerstate.Idle:
		// A terminal plan with zero pending rows settles earlier partials/failures
		// (resolved directly or descoped) so stale workers do not linger.
		if scope.HasPlan && !scope.HasPendingPlan {
			return false
		}
		if !workerInActiveScope(snap, scope) {
			return false
		}
		if scope.HasPlan {
			return scope.HasPendingPlan
		}
		// Plan-free continuation: preserve acknowledged partial/blocked, failed
		// round without report, or an explicitly resumed assignment.
		if snap.View.State == workerstate.Failed || scope.ResumedAssignment {
			return true
		}
		if snap.Facts.OpenChanges {
			return true
		}
		if res, ok := snap.LatestResult(); ok {
			job, _ := r.job(res.JobID)
			switch api.WorkerTaskLegStatus(job) {
			case "partial", "blocked":
				return true
			}
		}
	}
	return false
}

// workerInActiveScope reports whether a settled worker belongs to the active
// user intent (or an explicitly resumed assignment) rather than a superseded
// earlier intent.
func workerInActiveScope(snap Snapshot, scope AffordanceScope) bool {
	if scope.ResumedAssignment {
		return true
	}
	latest, ok := snap.Latest()
	if !ok {
		return false
	}
	if len(scope.ActiveIntentJobIDs) > 0 {
		if scope.ActiveIntentJobIDs[strings.TrimSpace(latest.JobID)] {
			return true
		}
		if res, hasRes := snap.LatestResult(); hasRes && scope.ActiveIntentJobIDs[strings.TrimSpace(res.JobID)] {
			return true
		}
		// If the active intent has its own worker activity and does not include
		// this worker, treat this worker as belonging to a prior assignment.
		if !scope.ActiveIntentSince.IsZero() {
			if settledAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(latest.SettledAt)); err == nil && settledAt.Before(scope.ActiveIntentSince) {
				return false
			}
		}
		return false
	}
	if !scope.ActiveIntentSince.IsZero() {
		if settledAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(latest.SettledAt)); err == nil {
			return !settledAt.Before(scope.ActiveIntentSince)
		}
	}
	return true
}
