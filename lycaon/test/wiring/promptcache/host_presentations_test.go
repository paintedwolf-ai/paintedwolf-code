package promptcache

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
)

// Derive the obligations from committed jobs, independently of acknowledgements.
func verifyFanoutPresentations(ctx context.Context, handle db.DBTX, parent string, want int) error {
	var complete, owned, valid int
	err := handle.QueryRowContext(ctx, `
 WITH expected AS (
 SELECT r.id
 FROM worker_jobs j
 JOIN worker_results r ON r.worker_job_id=j.id AND r.status='complete'
 JOIN worker_attempts a ON a.id=r.worker_attempt_id AND a.worker_job_id=j.id AND a.status='succeeded'
 WHERE j.parent_session_id=?1 AND j.status='complete'
 ), facts AS (
 SELECT p.result_id, o.session_id, e.id,
   (n.result_id=e.id AND m.session_id=?1 AND p.lease_id='') OR
   (l.session_id=?1 AND l.resume_delivered_at IS NOT NULL AND json_extract(l.winner_json,'$.kind')=?2
    AND s.turn_id=a.turn_id AND p.notice_id='') AS route_valid
 FROM worker_result_presentations p
 LEFT JOIN expected e ON e.id=p.result_id
 JOIN model_outputs o ON o.id=p.output_id
 JOIN turn_attempts a ON a.id=o.turn_attempt_id
 LEFT JOIN worker_result_notices n ON n.message_id=p.notice_id
 LEFT JOIN messages m ON m.id=n.message_id
 LEFT JOIN wait_leases l ON l.id=p.lease_id
 LEFT JOIN turn_submissions s ON s.submission_id=l.id
 WHERE o.session_id=?1 OR e.id IS NOT NULL
 )
 SELECT (SELECT count(*) FROM expected),count(*),
 count(DISTINCT CASE WHEN route_valid AND session_id=?1 THEN id END) FROM facts`, parent, await.AllWorkersIdle).Scan(&complete, &owned, &valid)
	if err != nil {
		return err
	}
	if complete != want || owned != complete || valid != complete {
		return fmt.Errorf("terminal result coverage: %d committed, %d presentations, %d with valid ownership, expected %d", complete, owned, valid, want)
	}
	return nil
}
