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

// BaseState classifies a stacked worker's recorded base result once at fact
// gathering: unchanged, open, shelved, landed, rejected, or unknown.
type BaseState string

const (
	BaseStateNone      BaseState = ""
	BaseStateUnchanged BaseState = "unchanged"
	BaseStateOpen      BaseState = "open"
	BaseStateShelved   BaseState = "shelved"
	BaseStateLanded    BaseState = "landed"
	BaseStateRejected  BaseState = "rejected"
	BaseStateUnknown   BaseState = "unknown"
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
	// LaneBaseResultID names the base result baked into the current lane
	// preparation, or empty when the lane was prepared from trunk.
	LaneBaseResultID string
	// BaseResultID, BaseState, and BaseChange describe the earlier result a
	// stacked worker builds on, read from worker_dependencies. BaseCheckpoint
	// is populated while that base is open or shelved.
	BaseResultID      string
	BaseState         BaseState
	BaseUnknownReason string
	BaseChange        ChangeState
	BaseCheckpoint    string
	// LastChange is the fate of the latest settled result that has changes;
	// LastResultID names that result, which a refresh or reset follows.
	LastChange   ChangeState
	LastResultID string
	// PriorCheckpoint is what the lane held before a rejected result: the
	// nearest earlier unlanded result, else a stacked worker's base. Empty
	// means current source.
	PriorCheckpoint string
	// PromotionUnsettled reports a landing that is applying or failed
	// without its recovery finishing.
	PromotionUnsettled bool
	// RefreshDone reports that the lane already holds the landed result,
	// because an idle refresh finished.
	RefreshDone bool
	// ResetDone reports that the lane was already reset after its latest
	// rejected result.
	ResetDone bool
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
	if !f.HasLane {
		return Selection{Action: ActionPrepare, FromCheckpoint: f.BaseCheckpoint}
	}
	switch f.LastChange {
	case ChangeLanded:
		if f.RefreshDone {
			return Selection{Action: ActionKeep}
		}
		return Selection{Action: ActionRefresh}
	case ChangeRejected:
		if f.ResetDone {
			if f.LaneBaseResultID != "" && f.LaneBaseResultID == f.BaseResultID && f.BaseChange == ChangeRejected {
				return Selection{Action: ActionRefresh}
			}
			return Selection{Action: ActionKeep}
		}
		return Selection{Action: ActionReset, FromCheckpoint: f.PriorCheckpoint}
	case ChangeNone, ChangeShelved:
		// If the base baked into this lane was rejected and the worker has no
		// shelved changes keeping it, recreate the lane anew from current source.
		if f.LastChange == ChangeNone && f.LaneBaseResultID != "" && f.LaneBaseResultID == f.BaseResultID && f.BaseChange == ChangeRejected {
			return Selection{Action: ActionRefresh}
		}
		// Corrections, shelved changes, a zero-edit or failed round that
		// recovered: the lane keeps its work.
		return Selection{Action: ActionKeep}
	default:
		return Selection{Action: ActionHold, Hold: HoldRecovery}
	}
}

// HasUnlandedBase reports whether the worker builds on a base result whose
// changes are open or shelved.
func (f Facts) HasUnlandedBase() bool {
	if f.BaseResultID == "" {
		return false
	}
	if f.BaseState != BaseStateNone {
		return f.BaseState == BaseStateOpen || f.BaseState == BaseStateShelved
	}
	return f.BaseChange.IsUnsettled()
}

// HoldsOpenWork reports whether the lane still holds unsettled changes that
// belong to its existing folders and must be settled before switching folders.
func (f Facts) HoldsOpenWork() bool {
	if f.PromotionUnsettled || f.RecoveryRequired || f.HoldersUnresolved || f.HasUnlandedBase() || f.BaseState == BaseStateUnknown {
		return true
	}
	switch f.LastChange {
	case ChangeLanded:
		return false
	case ChangeRejected:
		return f.PriorCheckpoint != ""
	case ChangeShelved:
		return true
	case ChangeNone:
		return f.LastResultID != ""
	default:
		return true
	}
}
