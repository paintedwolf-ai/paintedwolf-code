package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
)

type reservedRequest struct {
	session, delivery, worker, key string
}

func recoverRequests(ctx context.Context, s *Store) error {
	rows, err := s.db.QueryContext(ctx, `SELECT session_id,delivery_id,COALESCE(worker_job_id,''),destination_id FROM watch_deliveries
 WHERE destination_kind='request' AND state='reserved'`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var requests []reservedRequest
	for rows.Next() {
		var r reservedRequest
		if err := rows.Scan(&r.session, &r.delivery, &r.worker, &r.key); err != nil {
			return err
		}
		requests = append(requests, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range requests {
		if err := r.reconcile(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func (r reservedRequest) reconcile(ctx context.Context, s *Store) error {
	var request inject.WatchRequest
	release := strings.HasPrefix(r.key, "render:")
	if json.Unmarshal([]byte(r.key), &request) == nil && request.AttemptID != "" {
		var admitted, outstanding bool
		err := s.db.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM model_outputs WHERE session_id=? AND turn_attempt_id=? AND iteration=?),
 EXISTS(SELECT 1 FROM turn_attempts a JOIN turns t ON t.id=a.turn_id
 WHERE t.session_id=? AND t.active_attempt_id=a.id AND t.status IN ('running','recovering')
 AND a.id=? AND a.status='running')`, r.session, request.AttemptID, request.Iteration, r.session, request.AttemptID).Scan(&admitted, &outstanding)
		if err != nil {
			return err
		}
		if admitted {
			return CommitCollectBatch(ctx, s, r.session, r.delivery)
		}
		release = !outstanding
	}
	if r.worker != "" && !release {
		var retired bool
		err := s.db.QueryRowContext(ctx, `SELECT status IN ('complete','failed','canceled') FROM worker_jobs WHERE child_session_id=? AND id=?`, r.session, r.worker).Scan(&retired)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		release = retired
	}
	if release {
		return ReleaseCollectBatch(ctx, s, r.session, r.delivery)
	}
	return nil
}
