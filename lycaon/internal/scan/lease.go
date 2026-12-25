package scan

import (
	"context"
	"database/sql"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

const ScanClaimLease = 45 * time.Second

func (s *RunStore) RenewClaim(ctx context.Context, scanID, claimToken string) (bool, error) {
	now := time.Now().UTC()
	rows, err := s.tx.queries.RenewScanClaim(ctx, db.RenewScanClaimParams{
		HeartbeatAt: db.NullString(timelayout.Format(now)), LeaseExpiresAt: db.NullString(timelayout.Format(now.Add(ScanClaimLease))),
		ID: scanID, ClaimToken: db.NullString(claimToken),
	})
	if err != nil {
		return false, err
	}
	return rows == 1, nil
}

// RecoverExpiredClaims fails scans whose leases expired.
func (s *RunStore) RecoverExpiredClaims(ctx context.Context) ([]api.CodeScan, error) {
	now := timelayout.Format(time.Now().UTC())
	ids, err := s.tx.queries.ListExpiredScanIDs(ctx, db.NullString(now))
	if err != nil {
		return nil, err
	}
	var recovered []api.CodeScan
	for _, id := range ids {
		won := false
		err := s.tx.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
			changed, err := q.FailExpiredScanClaim(ctx, db.FailExpiredScanClaimParams{
				Error: db.NullString("scan interrupted after its host lease expired"), CompletedAt: db.NullString(now),
				ID: id, ExpiredBefore: db.NullString(now),
			})
			if err != nil || changed != 1 {
				return err
			}
			if err := q.SetScanRunFailure(ctx, db.SetScanRunFailureParams{
				CoverageStatus: string(api.ScanCoverageUnavailable),
				FailureCode:    "SCAN_LEASE_EXPIRED", ScanID: id,
			}); err != nil {
				return err
			}
			won = true
			return s.tx.emitScanTx(ctx, tx, id)
		})
		if err != nil {
			return nil, err
		}
		if won {
			if scan, err := s.reads.Get(ctx, id); err != nil {
				return nil, err
			} else if scan != nil {
				recovered = append(recovered, *scan)
			}
		}
	}
	return recovered, nil
}

func (s *RunStore) NextLeaseExpiry(ctx context.Context) (time.Time, error) {
	raw, err := s.tx.queries.NextScanLeaseExpiry(ctx)
	if err != nil {
		return time.Time{}, err
	}
	return db.ParseTime(raw)
}
