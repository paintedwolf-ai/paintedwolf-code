package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
)

//go:embed worker_finding_reads.sql
var workerFindingReadsSQL []byte

// A released job kept one cursor over its chat's findings: it had been shown
// each one up to it that others shared after the request the job ran under.
const releasedFindingsShown = `
	FROM worker_finding_delivery d
	JOIN worker_jobs j ON j.id = d.worker_job_id
	JOIN findings f ON f.session_id = j.parent_session_id AND f.id <= d.cursor AND f.agent != j.id
		AND f.created_at > COALESCE((
			SELECT m.ts FROM session_source_turns t JOIN messages m ON m.id = t.opening_message_id
			WHERE t.session_id = j.parent_session_id AND m.origin = 'user' AND m.ts <= j.created_at
			ORDER BY m.ord DESC LIMIT 1), j.created_at)
	WHERE j.child_session_id IS NOT NULL`

var workerFindingDeliveryRetirement = Retirement{
	Table:   "worker_finding_delivery",
	Capture: `SELECT j.child_session_id, f.id, d.response_id` + releasedFindingsShown + ` ORDER BY 1, 2`,
	Rebuild: `SELECT reader_session_id, finding_id, ref FROM shared_finding_reads ORDER BY 1, 2`,
}

// WorkerFindingReads records which shared findings each worker has seen, and
// fixes for each worker the request its findings count from. A request removed
// from the chat before the upgrade cannot be recovered, so such a worker counts
// from the latest one that remains before it.
func WorkerFindingReads() Part {
	return Part{
		Source: workerFindingReadsSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			for _, statement := range []string{
				string(workerFindingReadsSQL),
				`UPDATE workers SET findings_since = COALESCE((
					SELECT m.ts FROM session_source_turns t JOIN messages m ON m.id = t.opening_message_id
					WHERE t.session_id = workers.session_id AND m.origin = 'user' AND m.ts <= workers.created_at
					ORDER BY m.ord DESC LIMIT 1), created_at)`,
				// Read times were not recorded. A worker's own earlier findings,
				// which a later job of it was shown, are not addressed to it.
				`INSERT INTO shared_finding_reads (finding_id, reader_session_id, source, ref)
					SELECT f.id, j.child_session_id, 'presented', d.response_id` + releasedFindingsShown + `
					AND EXISTS (SELECT 1 FROM finding_addressees a WHERE a.finding_id = f.id AND a.reader_session_id = j.child_session_id)
					ORDER BY j.created_at
					ON CONFLICT DO NOTHING`,
			} {
				if _, err := tx.ExecContext(ctx, statement); err != nil {
					return err
				}
			}
			return DropReleased(ctx, tx, "source-manifests-and-command-records", workerFindingDeliveryRetirement)
		},
		Writes: func(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
			var jobs, shown int64
			if err := store.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs`).Scan(&jobs); err != nil {
				return 0, err
			}
			if err := store.QueryRowContext(ctx, `SELECT COUNT(*)`+releasedFindingsShown).Scan(&shown); err != nil {
				return 0, err
			}
			if jobs < 0 || shown < 0 {
				return 0, fmt.Errorf("negative finding read write count")
			}
			return uint64(jobs)*2048 + uint64(shown)*512, nil
		},
	}
}
