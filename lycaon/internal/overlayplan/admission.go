package overlayplan

import (
	"cmp"

	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Reason is why a result has no place in the landing order.
type Reason string

// The host refuses to land a result for one of these.
const (
	ReasonWorkerRunning    Reason = "worker_running"
	ReasonWorkerRecovering Reason = "worker_recovering"
	ReasonWorkerClosed     Reason = "worker_closed"
	ReasonApplying         Reason = "applying"
	ReasonRebasing         Reason = "rebasing"
	ReasonCycle            Reason = "ancestry_cycle"
	ReasonParent           Reason = "ancestor_unavailable"
	ReasonIncompatible     Reason = "ancestor_incompatible"
	ReasonUnreadable       Reason = "result_unreadable"
	ReasonNotAdmitted      Reason = "changes_not_admitted"
)

// The host would land a result with one of these, and the plan does not suggest it.
const (
	ReasonSuperseded    Reason = "superseded"
	ReasonShelved       Reason = "shelved"
	ReasonUnfinished    Reason = "unfinished"
	ReasonBaseNotPlaced Reason = "base_not_placed"
)

// Refuse is why the host will not land a result now, or empty when it will.
// Both the promotion and the plan ask it. worker is what the worker's own
// state refuses, and ancestry what the results it builds on do.
func Refuse(status api.WorkerMergeStatus, worker, ancestry Reason) Reason {
	switch status {
	case api.WorkerMergeStatusPending:
		return cmp.Or(worker, ancestry)
	case api.WorkerMergeStatusApplying:
		return ReasonApplying
	case api.WorkerMergeStatusRebasing:
		return ReasonRebasing
	case api.WorkerMergeStatusMerged, api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusAborted:
	}
	return ReasonNotAdmitted
}

// WorkerRefuses is why a worker's state admits no promotion, or empty.
func WorkerRefuses(view workerstate.View) Reason {
	if view.Admits(workerstate.OpPromote) {
		return ""
	}
	switch view.State {
	case workerstate.Closed:
		return ReasonWorkerClosed
	case workerstate.Recovering:
		return ReasonWorkerRecovering
	case workerstate.Working, workerstate.Waiting, workerstate.Asking:
		return ReasonWorkerRunning
	case workerstate.Planned, workerstate.Delivered, workerstate.Idle, workerstate.Failed:
	}
	return ReasonNotAdmitted
}

// AncestryRefuses is why the chain a result builds on cannot be composed, or empty.
func AncestryRefuses(task api.WorkerTask, lookup func(jobID string) (api.WorkerTask, bool), accepts func(api.WorkerTask) bool) Reason {
	return expand(task, lookup, accepts).refusal
}
