// Package workerlane keeps a worker's workspace lane across rounds: one
// workspace branch per worker, kept for corrections, rebuilt from source after
// a landing and reset after a rejection. The host chooses the workspace;
// neither agent does.
package workerlane

// Action is how the next round's workspace is obtained.
type Action string

const (
	// ActionSource runs a read round on current permitted source.
	ActionSource Action = "source"
	// ActionKeep reuses the lane as it is.
	ActionKeep Action = "keep"
	// ActionPrepare creates the worker's first lane, from FromCheckpoint
	// when the worker starts on an earlier result.
	ActionPrepare Action = "prepare"
	// ActionRefresh rebuilds the lane from current source after a landing.
	ActionRefresh Action = "refresh"
	// ActionReset rebuilds the lane from FromCheckpoint, or from source when
	// it is empty, after a rejection.
	ActionReset Action = "reset"
	// ActionSubject binds a reviewer to its sealed subject.
	ActionSubject Action = "subject"
	// ActionHold admits nothing until the reason clears.
	ActionHold Action = "hold"
)

// HoldReason names what blocks admission.
type HoldReason string

const (
	HoldRecovery          HoldReason = "recovery_required"
	HoldPromotion         HoldReason = "promotion_unsettled"
	HoldUnresolvedHolders HoldReason = "resources_unresolved"
)

// Facts describe a worker at admission.
type Facts struct {
	// Write reports the round's scope.
	Write bool
	// Reviewer binds the round to a sealed subject checkpoint.
	Reviewer          bool
	SubjectCheckpoint string
	// HasLane reports a lane branch the worker already holds.
	HasLane bool
	// LaneLost reports a held lane whose tree is gone and that nothing can
	// rebuild, as a mounted one stopped before it published is.
	LaneLost bool
	// Generation is the lane binding these facts were read at.
	Generation int64
	// LaneLanded reports that the project holds the worker's latest changes in
	// the lane. LaneRefused reports that the lane holds rejected changes.
	LaneLanded  bool
	LaneRefused bool
	// BuildFrom is the newest checkpoint a new lane may start on, of what the
	// lane or a stacked worker's base holds. Empty means current source.
	BuildFrom string
	// StartLeftOut reports that a new lane lacks the result the worker was started on, because a
	// rejection took it out.
	StartLeftOut bool
	// LastResultID names the latest settled result that has changes, which a
	// refresh or reset follows.
	LastResultID string
	// PromotionUnsettled reports a landing that is applying or failed
	// without its recovery finishing.
	PromotionUnsettled bool
	// RecoveryRequired reports a lane a failed or interrupted round left
	// that has not recovered.
	RecoveryRequired bool
	// HoldersUnresolved reports processes, mounts or other mutation
	// holders the last settlement could not release.
	HoldersUnresolved bool
}

// Selection is the chosen workspace for the next round.
type Selection struct {
	Action         Action     `json:"action"`
	FromCheckpoint string     `json:"from_checkpoint,omitempty"`
	Hold           HoldReason `json:"hold,omitempty"`
}

// Select chooses the workspace action from admission facts. A hold is checked
// first: a lane that is recovering, landing or holding live resources admits
// nothing.
func Select(f Facts) Selection {
	switch {
	case f.RecoveryRequired:
		return Selection{Action: ActionHold, Hold: HoldRecovery}
	case f.HoldersUnresolved:
		return Selection{Action: ActionHold, Hold: HoldUnresolvedHolders}
	case f.PromotionUnsettled:
		return Selection{Action: ActionHold, Hold: HoldPromotion}
	}
	if f.Reviewer {
		return Selection{Action: ActionSubject, FromCheckpoint: f.SubjectCheckpoint}
	}
	if !f.Write {
		return Selection{Action: ActionSource}
	}
	switch {
	case !f.HasLane, f.LaneLost && !f.LaneRefused && !f.LaneLanded:
		return Selection{Action: ActionPrepare, FromCheckpoint: f.BuildFrom}
	case f.LaneRefused:
		return Selection{Action: ActionReset, FromCheckpoint: f.BuildFrom}
	case f.LaneLanded:
		return Selection{Action: ActionRefresh}
	default:
		return Selection{Action: ActionKeep}
	}
}
