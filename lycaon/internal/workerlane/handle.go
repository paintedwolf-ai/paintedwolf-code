package workerlane

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// Checkpoints confirms a checkpoint can still be reconstructed.
type Checkpoints interface {
	VerifyCheckpointReconstructible(ctx context.Context, checkpointID string) (checkpoint.Manifest, error)
}

var (
	// ErrResultUnsettled reports a result whose round has not settled.
	ErrResultUnsettled = errors.New("result's round has not settled")
	// ErrHandleStale reports a result whose checkpoint can no longer be
	// reconstructed, so preview, promotion and rejection cannot name it.
	ErrHandleStale = errors.New("result no longer names its checkpoint")
	// ErrStackedBaseUnavailable refuses a stacked worker whose base result
	// cannot be named or reconstructed.
	ErrStackedBaseUnavailable = errors.New("stacked base result is unavailable")
)

// Handle resolves a result to its settled round and checkpoint. A round
// that changed nothing has a handle with no checkpoint.
func (s *Service) Handle(ctx context.Context, checkpoints Checkpoints, actor workerrecords.Actor, resultID string) (workerrecords.ResultSource, error) {
	ref, err := s.records.Result(ctx, actor, resultID)
	if err != nil {
		return workerrecords.ResultSource{}, err
	}
	return s.handleForRef(ctx, checkpoints, actor, ref)
}

func (s *Service) handleAnyState(ctx context.Context, checkpoints Checkpoints, actor workerrecords.Actor, resultID string) (workerrecords.ResultSource, error) {
	ref, err := s.records.ResultAnyState(ctx, actor, resultID)
	if err != nil {
		return workerrecords.ResultSource{}, err
	}
	return s.handleForRef(ctx, checkpoints, actor, ref)
}

func (s *Service) handleForRef(ctx context.Context, checkpoints Checkpoints, actor workerrecords.Actor, ref workerrecords.ResultRef) (workerrecords.ResultSource, error) {
	rounds, err := s.records.Rounds(ctx, actor, ref.WorkerID)
	if err != nil {
		return workerrecords.ResultSource{}, err
	}
	for _, r := range rounds {
		if r.JobID != ref.JobID {
			continue
		}
		if r.SettledAt == "" {
			return workerrecords.ResultSource{}, ErrResultUnsettled
		}
		h, err := r.ResultBase()
		if err != nil {
			return workerrecords.ResultSource{}, fmt.Errorf("%w: %s: %w", ErrHandleStale, r.ResultID, err)
		}
		if !h.Changed() {
			return h, nil
		}
		if checkpoints == nil {
			return workerrecords.ResultSource{}, fmt.Errorf("%w: %s: no checkpoint store", ErrHandleStale, h.CheckpointID)
		}
		if _, err := checkpoints.VerifyCheckpointReconstructible(ctx, h.CheckpointID); err != nil {
			return workerrecords.ResultSource{}, fmt.Errorf("%w: %s: %w", ErrHandleStale, h.CheckpointID, err)
		}
		return h, nil
	}
	return workerrecords.ResultSource{}, workerrecords.ErrRoundNotFound
}

var _ Checkpoints = (*recovery.Coordinator)(nil)
