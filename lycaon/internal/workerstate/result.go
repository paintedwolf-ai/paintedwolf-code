package workerstate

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
	// MergeStatus is the job's merge_status.
	MergeStatus string
}

// RoundChange derives the declared change state of a settled round.
// ResultChangeNone means the round has no changes; any other value means the
// round has changes in that state.
func RoundChange(f RoundChangeFacts) ResultChange {
	if f.HasCheckpoint {
		switch f.ChangeState {
		case string(ResultChangeLanded):
			return ResultChangeLanded
		case string(ResultChangeShelved):
			return ResultChangeShelved
		case string(ResultChangeRejected):
			return ResultChangeRejected
		}
		if f.MergeStatus == "rejected" || f.MergeStatus == "orphaned" {
			return ResultChangeRejected
		}
		return ResultChangeOpen
	}
	if !f.WriteScope || f.MergeStatus == "" || f.MergeStatus == "aborted" {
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
	switch f.MergeStatus {
	case "merged":
		return ResultChangeLanded
	case "rejected", "orphaned":
		return ResultChangeRejected
	case "pending", "applying", "rebasing":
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
// A closed, unusable, or recovering worker admits no result operations. An
// earlier settled result with open or shelved changes admits preview, review,
// and (when no promotion is in flight on its lineage) promote even while a
// later round is unsettled, including when the worker is asking. Reject and
// shelve are refused while a later round is unsettled because they reset or
// strand the workspace that round uses. Accounting is admitted whenever the
// result is unaccounted, with or without changes.
func DeriveResult(w Facts, r ResultFacts) []Operation {
	if w.Closed || w.SessionUnusable || w.Recovery || !r.Settled {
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
		ops = append(ops, OpReview)
	case ResultChangeShelved:
		ops = append(ops, OpPreview)
		if !r.PromotionInFlight {
			ops = append(ops, OpPromote)
		}
		if !laterUnsettled && !r.PromotionInFlight {
			ops = append(ops, OpReject)
		}
		ops = append(ops, OpReview)
	case ResultChangeNone, ResultChangeLanded, ResultChangeRejected:
	}
	if !r.Accounted {
		ops = append(ops, OpAccount)
	}
	return ops
}
