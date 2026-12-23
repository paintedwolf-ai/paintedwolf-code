package workerstate

// ResultChange is the disposition of a result's file changes.
type ResultChange string

const (
	ResultChangeNone     ResultChange = "none"
	ResultChangeOpen     ResultChange = "open"
	ResultChangeLanded   ResultChange = "landed"
	ResultChangeRejected ResultChange = "rejected"
	ResultChangeShelved  ResultChange = "shelved"
)

// AllResultChanges returns every ResultChange value in canonical order.
func AllResultChanges() []ResultChange {
	return []ResultChange{
		ResultChangeNone,
		ResultChangeOpen,
		ResultChangeLanded,
		ResultChangeRejected,
		ResultChangeShelved,
	}
}

// ResultFacts are the host facts one result's admitted operations derive from.
type ResultFacts struct {
	// Settled is true when the result's round has settled.
	Settled bool
	// HasCheckpoint is true when the round sealed file changes into a checkpoint.
	HasCheckpoint bool
	// Change is the disposition of the result's file changes.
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
	if r.HasCheckpoint {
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
	}
	if !r.Accounted {
		ops = append(ops, OpAccount)
	}
	return ops
}
