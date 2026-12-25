package watch

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/db"
)

type reservedRequest struct {
	session, delivery, worker, attempt string
	iteration                          int
}

func recoverRequests(ctx context.Context, s *Store) error {
	rows, err := s.db.QueryContext(ctx, `SELECT session_id,delivery_id,COALESCE(worker_job_id,''),COALESCE(request_attempt_id,''),COALESCE(request_iteration,0) FROM watch_deliveries
 WHERE destination_kind='request' AND state='reserved'`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var requests []reservedRequest
	for rows.Next() {
		var r reservedRequest
		if err := rows.Scan(&r.session, &r.delivery, &r.worker, &r.attempt, &r.iteration); err != nil {
			return err
		}
		requests = append(requests, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var left bootrecovery.Items
	for _, r := range requests {
		if err := left.Settled(ctx, bootrecovery.ItemChat, r.session, r.reconcile(ctx, s)); err != nil {
			return err
		}
	}
	return left.Err()
}

// reconcile commits a reservation whose provider request was admitted, keeps
// one whose attempt or worker is still outstanding, and releases the rest.
func (r reservedRequest) reconcile(ctx context.Context, s *Store) error {
	release := true
	if r.attempt != "" {
		var admitted, outstanding bool
		err := s.db.QueryRowContext(ctx, reconcileReservedRequestAttemptSQL, r.session, r.attempt, r.iteration, r.session, r.attempt).Scan(&admitted, &outstanding)
		if err != nil {
			return err
		}
		if admitted {
			return CommitCollectBatch(ctx, s, r.session, r.delivery)
		}
		release = !outstanding
	}
	if r.worker != "" && !release {
		retired, err := workerRetired(ctx, s.db, r.session, r.worker)
		if err != nil {
			return err
		}
		release = retired
	}
	if release {
		return ReleaseCollectBatch(ctx, s, r.session, r.delivery)
	}
	return nil
}

func workerRetired(ctx context.Context, q db.DBTX, sessionID, jobID string) (bool, error) {
	var retired bool
	err := q.QueryRowContext(ctx, reconcileReservedRequestWorkerSQL, sessionID, jobID).Scan(&retired)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	return retired, err
}
