package workerlane

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
)

// LaneState reads workspace and landing state for a worker's lane.
type LaneState interface {
	// PromotionUnsettled reports a landing of the job's changes that is
	// applying or failed without its recovery finishing.
	PromotionUnsettled(ctx context.Context, jobID string) (bool, error)
	// Readiness reports a lane branch that needs recovery, and one whose
	// processes, mounts or other writers were not released.
	Readiness(ctx context.Context, root string) (recoveryRequired, holdersUnresolved bool, err error)
	// Origin reads where a lane branch started from its own record.
	Origin(ctx context.Context, root string) (workspace.BranchOrigin, error)
}

// Assignment is what the next round is asked to be.
type Assignment struct {
	Write bool
	// Reviewer binds the round to the sealed result SubjectResultID names.
	Reviewer        bool
	SubjectResultID string
	// BaseResultID names the earlier result a stacked worker starts on.
	BaseResultID string
}

// FactsFor gathers the admission facts for a worker's next round.
func (s *Service) FactsFor(ctx context.Context, state LaneState, checkpoints Checkpoints, actor workerrecords.Actor, workerID string, a Assignment) (Facts, error) {
	f := Facts{Write: a.Write, Reviewer: a.Reviewer}
	if a.Reviewer {
		h, err := s.Handle(ctx, checkpoints, actor, a.SubjectResultID)
		if err != nil {
			return Facts{}, err
		}
		if !h.Changed() {
			return Facts{}, fmt.Errorf("%w: review subject %s has no checkpoint", ErrHandleStale, a.SubjectResultID)
		}
		f.SubjectCheckpoint = h.CheckpointID
	}
	if a.BaseResultID != "" {
		h, err := s.Handle(ctx, checkpoints, actor, a.BaseResultID)
		if err != nil {
			return Facts{}, err
		}
		f.BaseCheckpoint = h.CheckpointID
	}
	prep, hasLane, err := s.records.LatestPreparation(ctx, actor, workerID)
	if err != nil {
		return Facts{}, err
	}
	f.HasLane = hasLane
	var origin workspace.BranchOrigin
	if hasLane {
		if f.RecoveryRequired, f.HoldersUnresolved, err = state.Readiness(ctx, prep.PreparationRef); err != nil {
			return Facts{}, err
		}
		if origin, err = state.Origin(ctx, prep.PreparationRef); err != nil {
			return Facts{}, err
		}
		f.LaneLost = origin.Lost
		if len(origin.Chain) > 0 {
			f.LaneStart = origin.Chain[0]
		}
	}
	rounds, err := s.records.Rounds(ctx, actor, workerID)
	if err != nil {
		return Facts{}, err
	}
	changes, err := s.changeStates(ctx, actor, workerID)
	if err != nil {
		return Facts{}, err
	}
	// Rounds without changes leave the lane as it was, so the latest round
	// with a checkpoint decides it.
	last := -1
	for i := len(rounds) - 1; i >= 0; i-- {
		if rounds[i].SettledAt != "" && rounds[i].ResultID != "" && rounds[i].CheckpointID != "" {
			last = i
			break
		}
	}
	if last < 0 {
		return f, nil
	}
	lastRound := rounds[last]
	f.LastResultID = lastRound.ResultID
	f.LastChange = ChangeState(changes[lastRound.ResultID])
	for i := last; i >= 0; i-- {
		r := rounds[i]
		if r.CheckpointID == "" {
			continue
		}
		if i != last {
			if ChangeState(changes[r.ResultID]).IsSettled() {
				continue
			}
		}
		unsettled, pErr := state.PromotionUnsettled(ctx, r.JobID)
		if pErr != nil {
			return Facts{}, pErr
		}
		if unsettled {
			f.PromotionUnsettled = true
			break
		}
	}
	switch f.LastChange {
	case ChangeNone, ChangeShelved:
	case ChangeLanded:
		f.RefreshDone = hasLane && prep.SourceResultID == lastRound.ResultID
	case ChangeRejected:
		if hasLane && prep.SourceResultID == lastRound.ResultID {
			// The reset already happened; the lane is ready as it is.
			f.LastChange = ChangeNone
			break
		}
		f.PriorCheckpoint, err = checkpointBefore(rounds[:last+1], changes, origin.Chain)
		if err != nil {
			return Facts{}, err
		}
	default:
		return Facts{}, fmt.Errorf("unknown change disposition %q", f.LastChange)
	}
	return f, nil
}

// checkpointBefore is what the lane held before its latest result: the
// nearest earlier result whose changes are still unlanded, else what the lane
// started from, by its own record, below the worker's rejected results. It is
// empty when current source already holds everything earlier, which a landing
// guarantees: a landed result carries the unlanded results before it.
func checkpointBefore(rounds []workerrecords.Round, changes map[string]string, start []string) (string, error) {
	rejected := map[string]bool{}
	for i := len(rounds) - 1; i >= 0; i-- {
		r := rounds[i]
		if r.CheckpointID == "" {
			continue
		}
		switch ChangeState(changes[r.ResultID]) {
		case ChangeLanded:
			return "", nil
		case ChangeRejected:
			rejected[r.CheckpointID] = true
		case ChangeNone, ChangeShelved:
			return r.CheckpointID, nil
		default:
			return "", fmt.Errorf("unknown change disposition %q", changes[r.ResultID])
		}
	}
	for _, id := range start {
		if !rejected[id] {
			return id, nil
		}
	}
	return "", nil
}

func (s *Service) changeStates(ctx context.Context, actor workerrecords.Actor, workerID string) (map[string]string, error) {
	dispositions, err := s.records.Dispositions(ctx, actor, workerID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(dispositions))
	for _, d := range dispositions {
		out[d.ResultID] = d.ChangeState
	}
	return out, nil
}
