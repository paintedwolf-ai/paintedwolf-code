package workerlane

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/workerrecords"
)

// LaneState reads workspace and landing state for a worker's lane.
type LaneState interface {
	// PromotionUnsettled reports a landing of the job's changes that is
	// applying or failed without its recovery finishing.
	PromotionUnsettled(ctx context.Context, jobID string) (bool, error)
	// Readiness reports a lane branch that needs recovery.
	Readiness(ctx context.Context, root string) (recoveryRequired bool, err error)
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
	if err := s.loadBaseState(ctx, actor, workerID, &f); err != nil {
		return Facts{}, err
	}
	prep, hasLane, err := s.current(ctx, actor, workerID, nil)
	if err != nil {
		return Facts{}, err
	}
	f.HasLane = hasLane
	if hasLane {
		f.LaneBaseResultID = prep.BaseResultID
	}
	if hasLane && state != nil {
		if f.RecoveryRequired, err = state.Readiness(ctx, prep.PreparationRef); err != nil {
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
	// The last file result governs the lane, including pending work from an upgrade.
	last := -1
	for i := len(rounds) - 1; i >= 0; i-- {
		if rounds[i].SettledAt != "" && rounds[i].ResultID != "" && rounds[i].FileResult {
			last = i
			break
		}
	}
	if last < 0 {
		if !f.HasLane {
			if f.BaseState == BaseStateUnknown {
				return Facts{}, fmt.Errorf("%w: %s", ErrStackedBaseUnavailable, f.BaseUnknownReason)
			}
			if f.HasUnlandedBase() {
				if err := s.loadBaseCheckpoint(ctx, checkpoints, actor, &f); err != nil {
					return Facts{}, err
				}
			}
		}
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
		if hasLane && prep.SourceResultID == lastRound.ResultID {
			// The reset already happened; the lane is ready as it is.
			f.ResetDone = true
		}
		if !f.HasLane || !f.ResetDone {
			if f.BaseState == BaseStateUnknown {
				return Facts{}, fmt.Errorf("%w: %s", ErrStackedBaseUnavailable, f.BaseUnknownReason)
			}
			if f.HasUnlandedBase() {
				if err := s.loadBaseCheckpoint(ctx, checkpoints, actor, &f); err != nil {
					return Facts{}, err
				}
			}
		}
		f.PriorCheckpoint, err = checkpointBefore(rounds[:last], changes, f.BaseCheckpoint)
		if err != nil {
			return Facts{}, err
		}
	default:
		return Facts{}, fmt.Errorf("unknown change disposition %q", f.LastChange)
	}
	if !f.HasLane && f.BaseCheckpoint == "" {
		if f.BaseState == BaseStateUnknown {
			return Facts{}, fmt.Errorf("%w: %s", ErrStackedBaseUnavailable, f.BaseUnknownReason)
		}
		if f.HasUnlandedBase() {
			if err := s.loadBaseCheckpoint(ctx, checkpoints, actor, &f); err != nil {
				return Facts{}, err
			}
		}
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
		if !r.FileResult {
			continue
		}
		switch ChangeState(changes[r.ResultID]) {
		case ChangeLanded:
			return "", nil
		case ChangeRejected:
		case ChangeNone, ChangeShelved:
			source, err := r.ResultBase()
			if err != nil {
				return "", fmt.Errorf("%w: %s: %w", ErrHandleStale, r.ResultID, err)
			}
			return source.CheckpointID, nil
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
	ref, err := s.records.ResultAnyState(ctx, actor, baseResultID)
	if err != nil {
		f.BaseState = BaseStateUnknown
		f.BaseUnknownReason = err.Error()
		return nil
	}
	baseChanges, err := s.changeStates(ctx, actor, ref.WorkerID)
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
			if r.JobID != ref.JobID {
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
			if !errors.Is(hErr, workerrecords.ErrSourceUnavailable) {
				f.BaseState = BaseStateUnknown
				f.BaseUnknownReason = hErr.Error()
				return nil
			}
			break
		}
		unchanged, uErr := s.records.ResultUnchanged(ctx, ref.JobID)
		if uErr != nil {
			f.BaseState = BaseStateUnknown
			f.BaseUnknownReason = uErr.Error()
			return nil
		}
		if unchanged {
			f.BaseState = BaseStateUnchanged
			return nil
		}
		f.BaseState = BaseStateUnknown
		f.BaseUnknownReason = fmt.Sprintf("base result %s has changes without a checkpoint", baseResultID)
	default:
		f.BaseState = BaseStateUnknown
		f.BaseUnknownReason = fmt.Sprintf("unknown base disposition %q", f.BaseChange)
	}
	return nil
}

// loadBaseCheckpoint fetches and verifies the checkpoint of an open or shelved
// base result. Callers only invoke it when HasUnlandedBase() is true.
func (s *Service) loadBaseCheckpoint(ctx context.Context, checkpoints Checkpoints, actor workerrecords.Actor, f *Facts) error {
	h, err := s.handleAnyState(ctx, checkpoints, actor, f.BaseResultID)
	if err != nil {
		return err
	}
	if h.CheckpointID == "" {
		return fmt.Errorf("%w: base result %s has no checkpoint", ErrStackedBaseUnavailable, f.BaseResultID)
	}
	f.BaseCheckpoint = h.CheckpointID
	return nil
}
