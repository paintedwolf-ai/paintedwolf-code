package workerlane

import (
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// LaneState reads workspace and landing state for a worker's lane.
type LaneState interface {
	// PromotionUnsettled reports a landing of the job's changes that is
	// applying or failed without its recovery finishing.
	PromotionUnsettled(ctx context.Context, jobID string) (bool, error)
	// Readiness reports a lane branch that needs recovery.
	Readiness(ctx context.Context, root string) (recoveryRequired bool, err error)
	// Origin reads where a lane branch started from its own record.
	Origin(ctx context.Context, root string) (workspace.BranchOrigin, error)
	// Holds names the checkpoints a lane's next one is built on: the last one a
	// result holds, else what the lane was prepared from.
	Holds(ctx context.Context, root string, settled workspace.SettledCheckpoint) ([]string, error)
}

// Assignment is what the next round is asked to be.
type Assignment struct {
	Write bool
	// Reviewer binds the round to the sealed result SubjectResultID names.
	Reviewer        bool
	SubjectResultID string
	// BaseJobID names the job whose result a stacked worker was asked to
	// start on.
	BaseJobID string
}

// FactsFor gathers the admission facts for a worker's next round. A write round
// needs the lineage of its chat's results.
func (s *Service) FactsFor(ctx context.Context, state LaneState, lineage *resultlineage.Lineage, checkpoints Checkpoints, actor workerrecords.Actor, workerID string, a Assignment) (Facts, error) {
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
	prep, hasLane, err := s.current(ctx, actor, workerID)
	if err != nil {
		return Facts{}, err
	}
	f.HasLane, f.Generation, f.StartLeftOut = hasLane, prep.BindingGeneration, prep.StartLeftOut
	if hasLane {
		if f.RecoveryRequired, err = state.Readiness(ctx, prep.PreparationRef); err != nil {
			return Facts{}, err
		}
		origin, err := state.Origin(ctx, prep.PreparationRef)
		if err != nil {
			return Facts{}, err
		}
		switch origin {
		case workspace.BranchPresent:
		case workspace.BranchRecoverable, workspace.BranchLost:
			f.LaneLost = true
		default:
			return Facts{}, fmt.Errorf("unknown worker folder state %d", origin)
		}
	}
	rounds, err := s.records.Rounds(ctx, actor, workerID)
	if err != nil {
		return Facts{}, err
	}
	changes, undoneAt, err := s.changeStates(ctx, actor, workerID)
	if err != nil {
		return Facts{}, err
	}
	if a.Write && !a.Reviewer {
		if hasLane {
			err = f.readLane(ctx, state, lineage, prep.PreparationRef, workerID, a.BaseJobID, rounds, prep.CreatedAt < undoneAt)
		} else if a.BaseJobID != "" {
			err = f.readBase(ctx, lineage, checkpoints, a.BaseJobID)
		}
		if err != nil {
			return Facts{}, err
		}
	}
	last := -1
	for i := len(rounds) - 1; i >= 0; i-- {
		if rounds[i].SettledAt != "" && rounds[i].ResultID != "" && rounds[i].FileResult {
			last = i
			break
		}
	}
	if last < 0 {
		return f, nil
	}
	f.LastResultID = rounds[last].ResultID
	for i := last; i >= 0; i-- {
		r := rounds[i]
		if !r.FileResult {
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
	return f, nil
}

// readBase finds where a first lane starts: the base result, or what remains of
// it once changes it carries were rejected or landed.
func (f *Facts) readBase(ctx context.Context, lineage *resultlineage.Lineage, checkpoints Checkpoints, baseJobID string) error {
	start, refused, err := lineage.BuildOn(baseJobID)
	f.StartLeftOut = refused
	if err != nil || start == "" {
		return err
	}
	if checkpoints == nil {
		return fmt.Errorf("%w: %s: no checkpoint store", ErrHandleStale, start)
	}
	if _, err := checkpoints.VerifyCheckpointReconstructible(ctx, start); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrHandleStale, start, err)
	}
	f.BuildFrom = start
	return nil
}

// readLane decides whether the next round can build on what the lane holds.
// beforeUndo reports a lane prepared before a rewind undid a landing.
func (f *Facts) readLane(ctx context.Context, state LaneState, lineage *resultlineage.Lineage, root, workerID, baseJobID string, rounds []workerrecords.Round, beforeUndo bool) error {
	holds, err := state.Holds(ctx, root, func(checkpointID string) bool {
		return slices.ContainsFunc(rounds, func(r workerrecords.Round) bool {
			return r.SettledAt != "" && r.SealedCheckpoint() == checkpointID
		})
	})
	if err != nil {
		return err
	}
	if len(holds) == 0 {
		f.LaneUndone = beforeUndo
		return nil
	}
	if f.BuildFrom, f.LaneRefused, err = lineage.RestartPoint(holds[0]); err != nil {
		return err
	}
	if f.LaneRefused && baseJobID != "" && !f.StartLeftOut {
		if _, f.StartLeftOut, err = lineage.BuildOn(baseJobID); err != nil {
			return err
		}
	}
	held, known, err := lineage.ResultAt(holds[0])
	f.LaneLanded = known && held.WorkerID == workerID && held.Status == api.WorkerMergeStatusMerged
	return err
}

// changeStates lists each result's recorded change and when a rewind last
// undid one of the worker's landings.
func (s *Service) changeStates(ctx context.Context, actor workerrecords.Actor, workerID string) (map[string]string, string, error) {
	dispositions, err := s.records.Dispositions(ctx, actor, workerID)
	if err != nil {
		return nil, "", err
	}
	undoneAt := ""
	out := make(map[string]string, len(dispositions))
	for _, d := range dispositions {
		state := ChangeState(d.ChangeState)
		if !state.IsSettled() && !state.IsUnsettled() {
			return nil, "", fmt.Errorf("unknown change disposition %q for result %s", state, d.ResultID)
		}
		out[d.ResultID] = d.ChangeState
		undoneAt = max(undoneAt, d.UndoneAt)
	}
	return out, undoneAt, nil
}
