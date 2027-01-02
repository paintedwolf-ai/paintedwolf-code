package worker

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// mergeApplyLease bounds promotion heartbeat gaps.
const mergeApplyLease = 45 * time.Second

// BeginMergeApply leases a pending branch.
func (s *SQLStore) BeginMergeApply(ctx context.Context, jobID string) (string, bool, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return "", false, nil
	}
	token := uuid.NewString()
	now := time.Now().UTC()
	won, err := s.casInTx(ctx, jobID, func(q *db.Queries) (int64, error) {
		return q.BeginWorkerJobMergeApply(ctx, db.BeginWorkerJobMergeApplyParams{
			ClaimToken:     db.NullString(token),
			HeartbeatAt:    db.NullString(timelayout.Format(now)),
			LeaseExpiresAt: db.NullString(timelayout.Format(now.Add(mergeApplyLease))),
			ID:             jobID,
		})
	})
	if err != nil || !won {
		return "", false, err
	}
	return token, true, nil
}

// RenewMergeApply extends the merge-apply lease while the apply is live.
func (s *SQLStore) RenewMergeApply(ctx context.Context, jobID, claimToken string) (bool, error) {
	now := time.Now().UTC()
	n, err := s.queries.RenewWorkerJobMergeClaim(ctx, db.RenewWorkerJobMergeClaimParams{
		HeartbeatAt:    db.NullString(timelayout.Format(now)),
		LeaseExpiresAt: db.NullString(timelayout.Format(now.Add(mergeApplyLease))),
		ID:             jobID,
		ClaimToken:     db.NullString(claimToken),
	})
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// ExpireMergeApply ends the claim of a landing that stays interrupted, so that
// the next attempt can take it over at once.
func (s *SQLStore) ExpireMergeApply(ctx context.Context, jobID, claimToken string) error {
	_, err := s.queries.RenewWorkerJobMergeClaim(ctx, db.RenewWorkerJobMergeClaimParams{
		ID: jobID, ClaimToken: db.NullString(claimToken),
	})
	return err
}

// ReleaseMergeApply returns an applying branch to pending under its claim.
func (s *SQLStore) ReleaseMergeApply(ctx context.Context, jobID, claimToken string) error {
	jobID = strings.TrimSpace(jobID)
	return s.mutateInTx(ctx, jobID, func(q *db.Queries) error {
		return releaseMergeClaim(ctx, q, jobID, claimToken)
	})
}

func releaseMergeClaim(ctx context.Context, q *db.Queries, jobID, token string) error {
	n, err := q.ReleaseWorkerJobMergeApply(ctx, db.ReleaseWorkerJobMergeApplyParams{
		ID: jobID, ClaimToken: db.NullString(token),
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return errMergeApplyClaimLost
	}
	return nil
}

// ReclaimExpiredMergeApply takes over an expired apply lease.
func (s *SQLStore) ReclaimExpiredMergeApply(ctx context.Context, jobID string) (string, bool, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return "", false, nil
	}
	token := uuid.NewString()
	now := time.Now().UTC()
	won, err := s.casInTx(ctx, jobID, func(q *db.Queries) (int64, error) {
		return q.ReclaimExpiredWorkerJobMergeApply(ctx, db.ReclaimExpiredWorkerJobMergeApplyParams{
			ClaimToken:     db.NullString(token),
			HeartbeatAt:    db.NullString(timelayout.Format(now)),
			LeaseExpiresAt: db.NullString(timelayout.Format(now.Add(mergeApplyLease))),
			ID:             jobID,
			ExpiredBefore:  db.NullString(timelayout.Format(now)),
		})
	})
	if err != nil || !won {
		return "", false, err
	}
	return token, true, nil
}

// MergeApplyLapsed reports whether ReclaimExpiredMergeApply would take the job.
func (s *SQLStore) MergeApplyLapsed(ctx context.Context, jobID string) (bool, error) {
	n, err := s.queries.CountLapsedWorkerJobMergeApply(ctx, db.CountLapsedWorkerJobMergeApplyParams{
		ID: strings.TrimSpace(jobID), ExpiredBefore: db.NullString(timelayout.Format(time.Now().UTC())),
	})
	return n > 0, err
}

// ListMergeApplying returns job ids whose merge status is applying.
func (s *SQLStore) ListMergeApplying(ctx context.Context) ([]string, error) {
	return s.queries.ListMergeApplyingWorkerJobIDs(ctx)
}
