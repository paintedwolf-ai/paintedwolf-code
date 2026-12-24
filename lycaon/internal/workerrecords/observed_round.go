package workerrecords

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
)

// RoundMovedError reports a live round that the sender's observed round does
// not lead to.
type RoundMovedError struct {
	Observed int64
	Live     int64
}

func (e *RoundMovedError) Error() string {
	return fmt.Sprintf("worker is on round %d, which round %d did not lead to", e.Live, e.Observed)
}

// CheckObservedRound accepts the round the sender observed (zero for a worker
// with none) and any round reached from it by the rounds settlement admitted.
func (s *Store) CheckObservedRound(ctx context.Context, workerID string, observed int64) error {
	return checkObservedRound(ctx, s.q, workerID, &observed)
}

func checkObservedRound(ctx context.Context, q *db.Queries, workerID string, observed *int64) error {
	if observed == nil {
		return nil
	}
	reach, err := q.ObservedWorkerRoundReach(ctx, db.ObservedWorkerRoundReachParams{WorkerID: workerID, Observed: *observed})
	if err != nil {
		return err
	}
	if reach.Reached != reach.Live || *observed > reach.Live {
		return &RoundMovedError{Observed: *observed, Live: reach.Live}
	}
	return nil
}
