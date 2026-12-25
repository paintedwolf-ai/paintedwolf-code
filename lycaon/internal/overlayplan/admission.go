package overlayplan

import (
	"cmp"
	"slices"

	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Reason is why a result has no place in the landing order.
type Reason string

// The host refuses to land a result for one of these.
const (
	ReasonWorkerRecovering Reason = "worker_recovering"
	ReasonWorkerClosed     Reason = "worker_closed"
	ReasonApplying         Reason = "applying"
	ReasonRebasing         Reason = "rebasing"
	// ReasonBaseRejected means it carries changes that were rejected.
	ReasonBaseRejected Reason = "base_rejected"
	// ReasonBaseLanding means a landing that shares changes with it has not settled.
	ReasonBaseLanding Reason = "base_landing"
	// ReasonBaseUnrecorded means it carries work that belongs to no result.
	ReasonBaseUnrecorded Reason = "base_unrecorded"
	ReasonUnreadable     Reason = "result_unreadable"
	// ReasonTooManyFiles means it changes more files than a plan merges. It can land.
	ReasonTooManyFiles Reason = "too_many_files"
	ReasonNotAdmitted  Reason = "changes_not_admitted"
)

// A landing without further input is refused until this has happened. The result
// keeps its place in the order.
const (
	// NeedsPreview means the project or the result changed since its preview.
	NeedsPreview Reason = "needs_preview"
	// NeedsResolution means a file conflicts and somebody has to choose.
	NeedsResolution Reason = "needs_resolution"
	// NeedsOthersFirst means its conflicts are gone once other results landed.
	NeedsOthersFirst Reason = "needs_others_first"
	// NeedsValidSyntax means the merged files would not parse.
	NeedsValidSyntax Reason = "needs_valid_syntax"
	// NeedsSyntaxCheck means the host could not finish checking whether they parse.
	NeedsSyntaxCheck Reason = "syntax_unchecked"
)

// The host would land a result with one of these, and the plan does not suggest it.
const (
	ReasonSuperseded    Reason = "superseded"
	ReasonShelved       Reason = "shelved"
	ReasonUnfinished    Reason = "unfinished"
	ReasonBaseNotPlaced Reason = "base_not_placed"
)

// refuse is why the host will not land a result now, or empty when it will.
func refuse(status api.WorkerMergeStatus, worker, carried Reason) Reason {
	switch status {
	case api.WorkerMergeStatusPending:
		return cmp.Or(worker, carried)
	case api.WorkerMergeStatusApplying:
		return ReasonApplying
	case api.WorkerMergeStatusRebasing:
		return ReasonRebasing
	case api.WorkerMergeStatusMerged, api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusAborted:
	}
	return ReasonNotAdmitted
}

// WorkerRefuses is why a worker admits no landing of a settled result, or empty.
// stored reports that the result holds changes.
func WorkerRefuses(worker workerstate.Facts, stored bool) Reason {
	result := workerstate.ResultFacts{Settled: true, HasCheckpoint: stored, Change: workerstate.ResultChangeOpen}
	if slices.Contains(workerstate.DeriveResult(worker, result), workerstate.OpPromote) {
		return ""
	}
	switch workerstate.Derive(worker).State {
	case workerstate.Closed:
		return ReasonWorkerClosed
	case workerstate.Recovering:
		return ReasonWorkerRecovering
	case workerstate.Working, workerstate.Waiting, workerstate.Asking, workerstate.Planned, workerstate.Delivered, workerstate.Idle, workerstate.Failed:
	}
	return ReasonNotAdmitted
}

// carried is what a result lands besides its own changes.
type carried struct {
	jobs []string
	// refusal is why the host cannot land it with them, or empty.
	refusal Reason
	// landings are the jobs whose unsettled landings are in its way.
	landings []string
}

func (src Sources) carried(jobID string) carried {
	if src.Lineage == nil {
		return carried{}
	}
	line, err := src.Lineage.Of(jobID)
	if err != nil {
		return carried{refusal: ReasonUnreadable}
	}
	var out carried
	for _, r := range line.Unlanded {
		out.jobs = append(out.jobs, r.JobID)
	}
	if out.landings, err = src.Lineage.Landings(jobID); err != nil {
		return carried{refusal: ReasonUnreadable}
	}
	switch {
	case len(out.landings) > 0:
		out.refusal = ReasonBaseLanding
	case line.Obstacle == nil:
	case line.Obstacle.Block == resultlineage.BlockRefused:
		out.refusal = ReasonBaseRejected
	case line.Obstacle.Block == resultlineage.BlockLanding:
		out.refusal = ReasonBaseLanding
	default:
		out.refusal = ReasonBaseUnrecorded
	}
	return out
}
