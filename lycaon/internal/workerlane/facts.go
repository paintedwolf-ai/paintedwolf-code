package workerlane

import (
	"context"
	"fmt"
	"strings"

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
}

// Assignment is what the next round is asked to be.
type Assignment struct {
	Write bool
	// Reviewer binds the round to the sealed result SubjectResultID names.
	Reviewer        bool
	SubjectResultID string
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
	if err := s.loadBaseFacts(ctx, checkpoints, actor, workerID, &f); err != nil {
		return Facts{}, err
	}
	prep, hasLane, err := s.records.LatestPreparation(ctx, actor, workerID)
	if err != nil {
		return Facts{}, err
	}
	f.HasLane = hasLane
	if hasLane && state != nil {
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
	if state != nil {
		if f.PromotionUnsettled, err = state.PromotionUnsettled(ctx, lastRound.JobID); err != nil {
			return Facts{}, err
		}
	}
	switch f.LastChange {
	case ChangeNone, ChangeShelved:
	case ChangeLanded:
		f.RefreshDone = hasLane && prep.SourceResultID == lastRound.ResultID
	case ChangeRejected:
		f.PriorCheckpoint, err = checkpointBefore(rounds[:last], changes, f.BaseCheckpoint)
		if err != nil {
			return Facts{}, err
		}
		if hasLane && prep.SourceResultID == lastRound.ResultID {
			// The reset already happened; the lane is ready as it is.
			f.ResetDone = true
		}
	default:
		return Facts{}, fmt.Errorf("unknown change disposition %q", f.LastChange)
	}
	return f, nil
}

// checkpointBefore is what the lane held before its latest result: the
// nearest earlier result whose changes are still unlanded, else the base a
// stacked worker started on. It is empty when current source already holds
// everything earlier, which a landing guarantees: a landed result carries the
// unlanded results before it.
func checkpointBefore(earlier []workerrecords.Round, changes map[string]string, base string) (string, error) {
	for i := len(earlier) - 1; i >= 0; i-- {
		r := earlier[i]
		if r.CheckpointID == "" {
			continue
		}
		switch ChangeState(changes[r.ResultID]) {
		case ChangeLanded:
			return "", nil
		case ChangeRejected:
		case ChangeNone, ChangeShelved:
			return r.CheckpointID, nil
		default:
			return "", fmt.Errorf("unknown change disposition %q", changes[r.ResultID])
		}
	}
	return base, nil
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

// loadBaseFacts reads the worker's recorded base result from worker_dependencies.
// A base that has already landed or been rejected leaves BaseCheckpoint empty so
// resets and folder switches follow current source; an unsettled base keeps its
// checkpoint and counts as open work.
func (s *Service) loadBaseFacts(ctx context.Context, checkpoints Checkpoints, actor workerrecords.Actor, workerID string, f *Facts) error {
	deps, err := s.records.Dependencies(ctx, actor, workerID)
	if err != nil {
		return err
	}
	baseResultID := ""
	for _, d := range deps {
		if id := strings.TrimSpace(d.BaseResultID); id != "" {
			baseResultID = id
			break
		}
	}
	if baseResultID == "" {
		return nil
	}
	f.BaseResultID = baseResultID
	ref, err := s.records.Result(ctx, actor, baseResultID)
	if err != nil {
		return err
	}
	baseChanges, err := s.changeStates(ctx, actor, ref.WorkerID)
	if err != nil {
		return err
	}
	f.BaseChange = ChangeState(baseChanges[baseResultID])
	if !f.BaseChange.IsUnsettled() {
		return nil
	}
	if checkpoints != nil {
		h, err := s.Handle(ctx, checkpoints, actor, baseResultID)
		if err != nil {
			return err
		}
		f.BaseCheckpoint = h.CheckpointID
		return nil
	}
	rounds, err := s.records.Rounds(ctx, actor, ref.WorkerID)
	if err != nil {
		return err
	}
	for _, r := range rounds {
		if r.JobID == ref.JobID {
			f.BaseCheckpoint = r.CheckpointID
			return nil
		}
	}
	return nil
}
