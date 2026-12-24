package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed record_commits.sql
var recordCommitsSQL []byte

// RecordCommits retains each SQL commit's record requests with their outcome.
func RecordCommits() Part {
	return Part{Source: recordCommitsSQL, Writes: func(context.Context, DBTX, uint64) (uint64, error) {
		return 4 * 65536, nil
	}, Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, string(recordCommitsSQL))
		return err
	}}
}
