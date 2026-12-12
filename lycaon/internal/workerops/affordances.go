package workerops

import (
	"context"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// SessionAffordances summarizes transient worker-control tools justified by a
// coordinator session's current workers. These controls are derived per request
// from scoped workerstate views: they never expand the base floor and are never
// persisted as explicit tool requests.
type SessionAffordances struct {
	InstructWorker bool
	WorkerHistory  bool
	Wait           bool
	AnswerDecision bool
	WorkerCancel   bool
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

// SessionAffordances derives the worker-control affordances for actor's
// coordinator session from scoped workerstate operation sets. openAssignment
// is true when the parent assignment still has open work (for example pending
// progress rows or a resumed assignment) even after worker results are accounted.
func (r Reader) SessionAffordances(ctx context.Context, actor workerrecords.Actor, openAssignment bool) (SessionAffordances, error) {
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
		if r.workerHasOpenWork(snap, openAssignment) {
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

func (r Reader) workerHasOpenWork(snap Snapshot, openAssignment bool) bool {
	switch snap.View.State {
	case workerstate.Working, workerstate.Delivered, workerstate.Failed:
		return true
	case workerstate.Idle:
		if openAssignment || snap.Facts.OpenChanges {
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
