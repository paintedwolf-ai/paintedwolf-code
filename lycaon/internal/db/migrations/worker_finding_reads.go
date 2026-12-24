package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
)

//go:embed worker_finding_reads.sql
var workerFindingReadsSQL []byte

// WorkerFindingReads records which shared findings each worker has seen, and
// fixes for each worker the request its findings count from. A request removed
// from the chat before the upgrade cannot be recovered, so such a worker counts
// from the latest one that remains before it.
func WorkerFindingReads() Part {
	return Part{
		Source: workerFindingReadsSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, string(workerFindingReadsSQL)); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE workers SET findings_since = COALESCE((
				SELECT m.ts FROM session_source_turns t JOIN messages m ON m.id = t.opening_message_id
				WHERE t.session_id = workers.session_id AND m.origin = 'user' AND m.ts <= workers.created_at
				ORDER BY m.ord DESC LIMIT 1), created_at)`)
			return err
		},
		Writes: func(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
			var jobs int64
			if err := store.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs`).Scan(&jobs); err != nil {
				return 0, err
			}
			if jobs < 0 {
				return 0, fmt.Errorf("negative worker job count")
			}
			return uint64(jobs) * 2048, nil
		},
	}
}
