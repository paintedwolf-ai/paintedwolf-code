package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed pending_compaction_enrichment.sql
var pendingCompactionEnrichmentSQL []byte

// PendingCompactionEnrichment adds durable per-session staged compaction
// enrichment candidates and their spill reference ownership table.
func PendingCompactionEnrichment() Part {
	return Part{
		Source: pendingCompactionEnrichmentSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(pendingCompactionEnrichmentSQL))
			return err
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) {
			return 1 << 20, nil
		},
	}
}
