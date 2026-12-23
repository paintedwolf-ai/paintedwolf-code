package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"math"
)

//go:embed owed_results.sql
var owedResultsSQL []byte

// OwedResults adds the results a session has not been shown, what stopped a
// turn, and who canceled a worker job.
func OwedResults() Part {
	return Part{
		Source: owedResultsSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(owedResultsSQL))
			return err
		},
		Writes: owedResultsWrites,
	}
}

const (
	owedResultsFixedBytes = 1 << 20
	owedResultsRowBytes   = 1 << 10
)

// owedResultsWrites charges one row per settled job and the ALTERs' schema pages.
func owedResultsWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var jobs int64
	if err := store.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs`).Scan(&jobs); err != nil {
		return 0, err
	}
	if jobs < 0 || uint64(jobs) > (math.MaxUint64-owedResultsFixedBytes)/owedResultsRowBytes {
		return 0, fmt.Errorf("owed results migration write estimate overflows")
	}
	return owedResultsFixedBytes + owedResultsRowBytes*uint64(jobs), nil
}
