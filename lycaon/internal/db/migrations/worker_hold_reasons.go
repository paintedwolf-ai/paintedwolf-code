package migrations

import (
	"context"
	_ "embed"
)

//go:embed worker_hold_reasons.sql
var workerHoldReasonsSQL []byte

// workerHoldReasonsRowBytes covers the temporary table copy, hold_reason value,
// and page-split headroom for each rewritten held job or paused run.
const workerHoldReasonsRowBytes = 256

// WorkerHoldReasons records what a held job waits for, and whether the pause of
// a run holds its workers.
func WorkerHoldReasons() Part {
	p := sqlPart(workerHoldReasonsSQL, recoveryStorageWriteBytes)
	p.Writes = workerHoldReasonsWrites
	return p
}

func workerHoldReasonsWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var runPages, jobPages, pausedRuns, heldJobs uint64
	if err := store.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name = 'workflow_runs'`).Scan(&runPages); err != nil {
		return 0, err
	}
	if err := store.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name = 'worker_jobs'`).Scan(&jobPages); err != nil {
		return 0, err
	}
	if err := store.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflow_runs WHERE status = 'paused'`).Scan(&pausedRuns); err != nil {
		return 0, err
	}
	if err := store.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM worker_jobs
		WHERE status = 'held'
		   OR (status = 'pending' AND workflow_run_id IN (SELECT id FROM workflow_runs WHERE status = 'paused'))`).Scan(&heldJobs); err != nil {
		return 0, err
	}
	// Two passes over worker_jobs plus the temporary held-job table, and one pass over paused workflow_runs.
	return storageSum(
		runPages, runPages,
		jobPages, jobPages, jobPages, jobPages,
		pausedRuns*workerHoldReasonsRowBytes,
		3*heldJobs*workerHoldReasonsRowBytes,
		recoveryStorageWriteBytes,
	)
}
