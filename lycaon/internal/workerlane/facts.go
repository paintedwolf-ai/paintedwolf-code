package workerlane

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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
	f.LaneBaseResultID = prep.BaseResultID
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
		if err := s.loadBaseState(ctx, actor, workerID, &f); err != nil {
			return Facts{}, err
		}
		if !hasLane && f.BaseState == BaseStateUnknown {
			return Facts{}, fmt.Errorf("%w: %s", ErrStackedBaseUnavailable, f.BaseUnknownReason)
		}
		if hasLane {
			err = f.readLane(ctx, state, lineage, prep.PreparationRef, workerID, a.BaseJobID, rounds, prep.CreatedAt < undoneAt)
		} else if a.BaseJobID != "" {
			err = f.readBase(ctx, lineage, checkpoints, a.BaseJobID)
		} else if f.HasUnlandedBase() {
			err = s.loadBaseCheckpoint(ctx, checkpoints, actor, &f)
			f.BuildFrom = f.BaseCheckpoint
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

// loadBaseState reads the worker's recorded base result and classifies it once
// into unchanged, open, shelved, landed, rejected, or unknown without requiring
// the base worker to still be open.
func (s *Service) loadBaseState(ctx context.Context, actor workerrecords.Actor, workerID string, f *Facts) error {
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
		f.BaseState = BaseStateUnknown
		f.BaseUnknownReason = err.Error()
		return nil //nolint:nilerr // An unread base is a state of the worker.
	}
	baseChanges, _, err := s.changeStates(ctx, actor, ref.WorkerID)
	if err != nil {
		return err
	}
	f.BaseChange = ChangeState(baseChanges[baseResultID])
	switch f.BaseChange {
	case ChangeLanded:
		f.BaseState = BaseStateLanded
	case ChangeRejected:
		f.BaseState = BaseStateRejected
	case ChangeShelved:
		f.BaseState = BaseStateShelved
	case ChangeNone:
		baseRounds, err := s.records.Rounds(ctx, actor, ref.WorkerID)
		if err != nil {
			return err
		}
		for _, r := range baseRounds {
			if r.JobID != ref.JobID || r.SettledAt == "" || r.ResultID != baseResultID {
				continue
			}
			h, hErr := r.ResultBase()
			if hErr == nil {
				if h.Changed() {
					f.BaseState = BaseStateOpen
				} else {
					f.BaseState = BaseStateUnchanged
				}
				return nil
			}
			if errors.Is(hErr, workerrecords.ErrSourceUnavailable) && r.Changed() == nil {
				unchanged, err := s.jobs.ResultUnchanged(ctx, ref.JobID)
				if err != nil {
					hErr = err
				} else if unchanged {
					f.BaseState = BaseStateUnchanged
					return nil
				}
			}
			f.BaseState = BaseStateUnknown
			f.BaseUnknownReason = hErr.Error()
			return nil
		}
		f.BaseState = BaseStateUnknown
		f.BaseUnknownReason = fmt.Sprintf("base result %s has no settled round", baseResultID)
	default:
		f.BaseState = BaseStateUnknown
		f.BaseUnknownReason = fmt.Sprintf("unknown base disposition %q", f.BaseChange)
	}
	return nil
}

// loadBaseCheckpoint fetches and verifies the checkpoint of an open or shelved
// base result. Callers only invoke it when HasUnlandedBase() is true.
func (s *Service) loadBaseCheckpoint(ctx context.Context, checkpoints Checkpoints, actor workerrecords.Actor, f *Facts) error {
	h, err := s.Handle(ctx, checkpoints, actor, f.BaseResultID)
	if err != nil {
		return err
	}
	if h.CheckpointID == "" {
		return fmt.Errorf("%w: base result %s has no checkpoint", ErrStackedBaseUnavailable, f.BaseResultID)
	}
	f.BaseCheckpoint = h.CheckpointID
	return nil
}
