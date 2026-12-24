package worker

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
)

// BeginMergeApply claims a pending branch for landing.
func (s *SQLStore) BeginMergeApply(ctx context.Context, jobID string) (string, bool, error) {
	return s.claimMergeApply(ctx, jobID, func(q *db.Queries, id, token string) (int64, error) {
		return q.BeginWorkerJobMergeApply(ctx, db.BeginWorkerJobMergeApplyParams{ClaimToken: db.NullString(token), ID: id})
	})
}

// ReclaimMergeApply takes over a landing that ended without a result. The caller
// holds the promote lock, which every landing keeps for as long as it works.
func (s *SQLStore) ReclaimMergeApply(ctx context.Context, jobID string) (string, bool, error) {
	return s.claimMergeApply(ctx, jobID, func(q *db.Queries, id, token string) (int64, error) {
		return q.ReclaimWorkerJobMergeApply(ctx, db.ReclaimWorkerJobMergeApplyParams{ClaimToken: db.NullString(token), ID: id})
	})
}

func (s *SQLStore) claimMergeApply(ctx context.Context, jobID string, claim func(q *db.Queries, id, token string) (int64, error)) (string, bool, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return "", false, nil
	}
	token := uuid.NewString()
	won, err := s.casInTx(ctx, jobID, func(q *db.Queries) (int64, error) { return claim(q, jobID, token) })
	if err != nil || !won {
		return "", false, err
	}
	return token, true, nil
}

// ReleaseMergeApply returns an applying branch to pending under its claim.
func (s *SQLStore) ReleaseMergeApply(ctx context.Context, jobID, claimToken string) error {
	jobID = strings.TrimSpace(jobID)
	return s.mutateInTx(ctx, jobID, func(q *db.Queries) error {
		n, err := q.ReleaseWorkerJobMergeApply(ctx, db.ReleaseWorkerJobMergeApplyParams{
			ID:         jobID,
			ClaimToken: db.NullString(claimToken),
		})
		if err != nil {
			return err
		}
		if n != 1 {
			return errMergeApplyClaimLost
		}
		return nil
	})
}

// ListMergeApplying returns job ids whose merge status is applying.
func (s *SQLStore) ListMergeApplying(ctx context.Context) ([]string, error) {
	return s.queries.ListMergeApplyingWorkerJobIDs(ctx)
}
