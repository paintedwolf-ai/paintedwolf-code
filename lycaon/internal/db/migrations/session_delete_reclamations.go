package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed session_delete_reclamations.sql
var sessionDeleteReclamationsSQL []byte

// SessionDeleteReclamations decouples source_chat_files from session cascades
// and adds durable session delete reclamation tracking.
func SessionDeleteReclamations() Part {
	return Part{
		Source:        sessionDeleteReclamationsSQL,
		RebuildTables: true,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(sessionDeleteReclamationsSQL))
			return err
		},
		Writes: sessionDeleteReclamationsWrites,
	}
}

func sessionDeleteReclamationsWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var bytes uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(pgsize), 0)
FROM dbstat WHERE name IN ('source_chat_files', 'idx_source_chat_files_file')`).Scan(&bytes); err != nil {
		return 0, err
	}
	return storageSum(bytes, bytes, recoveryStorageWriteBytes)
}
