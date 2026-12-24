package workerlane

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/workerrecords"
)

// LaneState reads workspace and landing state for a worker's lane.
type LaneState interface {
	// PromotionUnsettled reports a landing of the job's changes that is
	// applying or failed without its recovery finishing.
	PromotionUnsettled(ctx context.Context, jobID string) (bool, error)
	// Readiness reports a lane branch that needs recovery, and one whose
	// processes, mounts or other writers were not released.
	Readiness(ctx context.Context, root string) (recoveryRequired, holdersUnresolved bool, err error)
	// BuiltOn names the jobs whose open changes the job's result was built on.
	BuiltOn(ctx context.Context, jobID string) ([]string, error)
}

// Assignment is what the next round is asked to be.
type Assignment struct {
	Write bool
	// Reviewer binds the round to the sealed result SubjectResultID names.
	Reviewer        bool
	SubjectResultID string
	// Base resolves the checkpoint of the result a stacked worker starts on,
	// empty when current source holds it. It is nil for an unstacked worker,
	// and asked only for a lane that starts there.
	Base func(context.Context) (string, error)
}

func (a Assignment) base(ctx context.Context) (string, error) {
	if a.Base == nil {
		return "", nil
	}
	return a.Base(ctx)
}

// ErrResultsDiverge refuses a first lane for a worker whose open results do
// not contain each other: a start on one would lack the other.
var ErrResultsDiverge = errors.New("worker has open results that do not contain each other")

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
	prep, hasLane, err := s.records.LatestPreparation(ctx, actor, workerID)
	if err != nil {
		return Facts{}, err
	}
	f.HasLane = hasLane
	if hasLane {
		if f.RecoveryRequired, f.HoldersUnresolved, err = state.Readiness(ctx, prep.PreparationRef); err != nil {
			return Facts{}, err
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
	if !hasLane && a.Write {
		return s.firstLane(ctx, state, checkpoints, actor, workerID, a, f, rounds, changes)
	}
	// Rounds without changes leave the lane as it was, so the latest round
	// with a checkpoint decides it.
	last := -1
	for i := len(rounds) - 1; i >= 0; i-- {
		if rounds[i].SettledAt != "" && rounds[i].ResultID != "" && rounds[i].Changed {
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
	if f.PromotionUnsettled, err = state.PromotionUnsettled(ctx, lastRound.JobID); err != nil {
		return Facts{}, err
	}
	switch f.LastChange {
	case ChangeNone, ChangeShelved:
	case ChangeLanded:
		f.RefreshDone = hasLane && prep.SourceResultID == lastRound.ResultID
		if f.RefreshDone || !lastRound.OwnBranch {
			break
		}
		// It landed without the open results before it, which the lane keeps.
		if f.PriorCheckpoint, err = checkpointBefore(ctx, checkpoints, rounds[:last], changes, a); err != nil {
			return Facts{}, err
		}
		if f.PriorCheckpoint != "" {
			f.LastChange = ChangeRejected
		}
	case ChangeRejected:
		if hasLane && prep.SourceResultID == lastRound.ResultID {
			// The reset already happened; the lane is ready as it is.
			f.LastChange = ChangeNone
			break
		}
		f.PriorCheckpoint, err = checkpointBefore(ctx, checkpoints, rounds[:last], changes, a)
		if err != nil {
			return Facts{}, err
		}
	default:
		return Facts{}, fmt.Errorf("unknown change disposition %q", f.LastChange)
	}
	return f, nil
}

// firstLane finds where a worker without a lane starts: on its latest open
// changes, else on its base. A worker has open changes and no lane when an
// upgrade recorded its rounds.
func (s *Service) firstLane(ctx context.Context, state LaneState, checkpoints Checkpoints, actor workerrecords.Actor, workerID string, a Assignment, f Facts, rounds []workerrecords.Round, changes map[string]string) (Facts, error) {
	var open []workerrecords.Round
	for _, r := range rounds {
		if r.SettledAt == "" || r.ResultID == "" || !r.Changed {
			continue
		}
		unsettled, err := state.PromotionUnsettled(ctx, r.JobID)
		if err != nil {
			return Facts{}, err
		}
		f.PromotionUnsettled = f.PromotionUnsettled || unsettled
		switch ChangeState(changes[r.ResultID]) {
		case ChangeNone, ChangeShelved:
			open = append(open, r)
		case ChangeLanded, ChangeRejected:
		default:
			return Facts{}, fmt.Errorf("unknown change disposition %q", changes[r.ResultID])
		}
	}
	if f.PromotionUnsettled {
		return f, nil
	}
	var err error
	if len(open) == 0 {
		f.StartCheckpoint, err = a.base(ctx)
		return f, err
	}
	latest := open[len(open)-1]
	contained, err := state.BuiltOn(ctx, latest.JobID)
	if err != nil {
		return Facts{}, err
	}
	for _, r := range open[:len(open)-1] {
		if latest.OwnBranch && !slices.Contains(contained, r.JobID) {
			return Facts{}, fmt.Errorf("%w: result %s", ErrResultsDiverge, r.ResultID)
		}
	}
	if f.StartCheckpoint, err = checkpointOf(ctx, checkpoints, latest); err != nil {
		return Facts{}, err
	}
	return f, nil
}

// checkpointBefore is what the lane held before its latest result: the
// nearest earlier result whose changes are still unlanded, else the base a
// stacked worker started on. It is empty when current source already holds
// everything earlier, which the landing of a lane's result guarantees: it
// carries the unlanded results before it.
func checkpointBefore(ctx context.Context, checkpoints Checkpoints, earlier []workerrecords.Round, changes map[string]string, a Assignment) (string, error) {
	for i := len(earlier) - 1; i >= 0; i-- {
		r := earlier[i]
		if !r.Changed {
			continue
		}
		switch ChangeState(changes[r.ResultID]) {
		case ChangeLanded:
			if !r.OwnBranch {
				return "", nil
			}
		case ChangeRejected:
		case ChangeNone, ChangeShelved:
			return checkpointOf(ctx, checkpoints, r)
		default:
			return "", fmt.Errorf("unknown change disposition %q", changes[r.ResultID])
		}
	}
	return a.base(ctx)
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
