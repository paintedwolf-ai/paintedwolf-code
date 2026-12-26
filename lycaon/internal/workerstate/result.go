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
