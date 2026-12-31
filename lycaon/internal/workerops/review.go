package workerops

import (
	"context"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
)

// ErrReviewNoChanges refuses a review of a result whose round changed nothing:
// there is no sealed checkpoint to read.
var ErrReviewNoChanges = errors.New("review subject has no changes")

// ReviewSettledError refuses a review of a result whose changes were already
// landed or rejected: nothing is left to review.
type ReviewSettledError struct {
	Worker string
	Change string
}

func (e *ReviewSettledError) Error() string {
	return "result of worker " + e.Worker + " was already " + e.Change
}

// Review names the subject a review of resultID binds: a settled result with
// changes neither landed nor rejected, whatever its worker is doing now. It
// records nothing; StartWorkerRound accounts for the result in the same
// transaction as the reviewer's round, and NoteReviewAccounted releases the
// in-memory progress latch after commit.
func (s *Service) Review(ctx context.Context, actor workerrecords.Actor, resultID string) (workerrecords.ReviewSubject, error) {
	ref, err := s.Reader.Records.Result(ctx, actor, resultID)
	if err != nil {
		return workerrecords.ReviewSubject{}, err
	}
	w, err := s.Reader.Records.Worker(ctx, actor, ref.WorkerID)
	if err != nil {
		return workerrecords.ReviewSubject{}, err
	}
	snap, err := s.Reader.Read(ctx, actor, w)
	if err != nil {
		return workerrecords.ReviewSubject{}, err
	}
	for _, r := range snap.Rounds {
		if r.ResultID != ref.ResultID || r.JobID != ref.JobID {
			continue
		}
		switch change := snap.Dispositions[ref.ResultID].ChangeState; change {
		case workerrecords.ChangeLanded, workerrecords.ChangeRejected:
			return workerrecords.ReviewSubject{}, &ReviewSettledError{Worker: w.Name, Change: change}
		}
		source, err := r.ResultBase()
		if err != nil {
			return workerrecords.ReviewSubject{}, err
		}
		if !source.Changed() {
			return workerrecords.ReviewSubject{}, ErrReviewNoChanges
		}
		rf, err := s.Reader.ResultFacts(ctx, snap, ref.ResultID)
		if err != nil {
			return workerrecords.ReviewSubject{}, err
		}
		ops := workerstate.DeriveResult(snap.Facts, rf)
		if !slices.Contains(ops, workerstate.OpReview) {
			return workerrecords.ReviewSubject{}, resultRefusal(snap, ref.ResultID, rf, ops, workerstate.OpReview)
		}
		return workerrecords.ReviewSubject{ResultID: ref.ResultID, WorkerID: ref.WorkerID, JobID: ref.JobID, CheckpointID: source.CheckpointID}, nil
	}
	return workerrecords.ReviewSubject{}, workerrecords.ErrRoundNotFound
}

// NoteReviewAccounted notifies the in-memory progress latch after the
// reviewer's round and result accounting have committed.
func (s *Service) NoteReviewAccounted(sessionID, jobID string) {
	s.accounted(sessionID, jobID)
}
