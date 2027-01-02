package workerstate

import "github.com/lycaon/lycaon/pkg/api"

// RoundChangeFacts are the host facts that determine whether a settled round
// has file changes and what state those changes are in. Modern checkpointed
// rounds and upgraded 1.0.x write rounds without a checkpoint share this rule.
type RoundChangeFacts struct {
	// HasCheckpoint is true when the round sealed file changes into a checkpoint.
	HasCheckpoint bool
	// ChangeState is the disposition's change_state (empty, "landed", "shelved", "rejected").
	ChangeState string
	// WriteScope is true when the job ran with write scope.
	WriteScope bool
	// MergeStatus is the job's declared merge status.
	MergeStatus api.WorkerMergeStatus
}

// RoundChange derives the declared change state of a settled round.
// ResultChangeNone means the round has no changes; any other value means the
// round has changes in that state.
func RoundChange(f RoundChangeFacts) ResultChange {
	if !f.HasCheckpoint && (!f.WriteScope || f.MergeStatus == "" || f.MergeStatus == api.WorkerMergeStatusAborted) {
		return ResultChangeNone
	}
	switch f.ChangeState {
	case string(ResultChangeLanded):
		return ResultChangeLanded
	case string(ResultChangeShelved):
		return ResultChangeShelved
	case string(ResultChangeRejected):
		return ResultChangeRejected
	}
	switch {
	case f.MergeStatus == api.WorkerMergeStatusMerged:
		return ResultChangeLanded
	case f.MergeStatus.IsRefused():
		return ResultChangeRejected
	case f.HasCheckpoint, f.MergeStatus.IsInFlight():
		return ResultChangeOpen
	default:
		return ResultChangeNone
	}
}

// ResultFacts are the host facts one result's admitted operations derive from.
type ResultFacts struct {
	// Settled is true when the result's round has settled.
	Settled bool
	// Change is the declared change state of the result's file changes,
	// derived from RoundChange. ResultChangeNone means no changes.
	Change ResultChange
	// Reviewable is true when the result has a sealed checkpoint that a review
	// worker can inspect.
	Reviewable bool
	// Accounted is true when the coordinator has accounted for this result.
	Accounted bool
	// LaterRoundUnsettled is true when a later round of the worker has not
	// settled (running, queued, parked, waiting, or asking).
	LaterRoundUnsettled bool
	// PromotionInFlight is true when a promotion or recovery is in flight on
	// this result's lineage.
	PromotionInFlight bool
}

// DeriveResult returns the operations admitted on one result given the
// worker's facts and that result's own facts.
//
// A recovering worker or an unsettled round admits no result operations.
// Closing a worker ends further work on it, not operations on its settled
// results: those follow the result's own facts (checkpoint, change disposition,
// later unsettled round, and promotion in flight). Accounting is admitted
// whenever the result is unaccounted, with or without changes.
func DeriveResult(w Facts, r ResultFacts) []Operation {
	if w.Recovery != NoRecovery || !r.Settled {
		return nil
	}
	laterUnsettled := r.LaterRoundUnsettled || (w.Latest != nil && !w.Latest.Settled)
	var ops []Operation
	switch r.Change {
	case ResultChangeOpen:
		ops = append(ops, OpPreview)
		if !r.PromotionInFlight {
			ops = append(ops, OpPromote)
		}
		if !laterUnsettled && !r.PromotionInFlight {
			ops = append(ops, OpReject, OpShelve)
		}
		if r.Reviewable {
			ops = append(ops, OpReview)
		}
	case ResultChangeShelved:
		ops = append(ops, OpPreview)
		if !r.PromotionInFlight {
			ops = append(ops, OpPromote)
		}
		if !laterUnsettled && !r.PromotionInFlight {
			ops = append(ops, OpReject)
		}
		if r.Reviewable {
			ops = append(ops, OpReview)
		}
	case ResultChangeNone, ResultChangeLanded, ResultChangeRejected:
	}
	if !r.Accounted {
		ops = append(ops, OpAccount)
	}
	return ops
}

// CanBuildOn decides whether a settled job can be named as the base of a new
// worker. Closing its worker leaves the result available until it is decided.
func CanBuildOn(job *api.WorkerTask) bool {
	return job.EffectiveScope().IsWrite() && job.MergeStatus.IsInFlight() && job.ResultDisposition == api.WorkerResultOpen
}
