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
	// ErrHandleStale indicates that another worker cannot open this result as a base.
	ErrHandleStale = errors.New("result has no usable checkpoint")
)

// Handle resolves a result to its settled round and checkpoint. A round
// that changed nothing has a handle with no checkpoint.
func (s *Service) Handle(ctx context.Context, checkpoints Checkpoints, actor workerrecords.Actor, resultID string) (workerrecords.ResultSource, error) {
	ref, err := s.records.Result(ctx, actor, resultID)
	if err != nil {
		return workerrecords.ResultSource{}, err
	}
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
			return workerrecords.ResultSource{}, fmt.Errorf("%w: %s: checkpoint store unavailable", ErrHandleStale, h.CheckpointID)
		}
		if _, err := checkpoints.VerifyCheckpointReconstructible(ctx, h.CheckpointID); err != nil {
			return workerrecords.ResultSource{}, fmt.Errorf("%w: %s: %w", ErrHandleStale, h.CheckpointID, err)
		}
		return h, nil
	}
	return workerrecords.ResultSource{}, workerrecords.ErrRoundNotFound
}

var _ Checkpoints = (*recovery.Coordinator)(nil)
