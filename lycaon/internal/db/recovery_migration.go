package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// MigrateRecoveryStorage runs while the installation lease excludes other app
// instances and before serving requests. A committed rewrite remains pending
// until compaction, search-index reconciliation and WAL truncation succeed.
func MigrateRecoveryStorage(ctx context.Context, database *Store, key string, migrate func(context.Context, *sql.Tx) (bool, error)) error {
	var state string
	err := database.QueryRowContext(ctx, "SELECT state FROM recovery_storage WHERE owner=?", key).Scan(&state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	switch state {
	case "complete":
		return nil
	case "":
		tx, err := database.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		touched, err := migrate(ctx, tx)
		if err != nil {
			return err
		}
		state = "complete"
		if touched {
			state = "compact"
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO recovery_storage(owner,state) VALUES(?,?)", key, state); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if !touched {
			return nil
		}
	case "compact":
	default:
		return fmt.Errorf("unexpected recovery storage migration state %q", state)
	}
	if _, err := database.ExecContext(withConnectionMaintenance(ctx), "VACUUM"); err != nil {
		return fmt.Errorf("compact recovery database: %w", err)
	}
	// Both external-content indexes use SQLite rowids, which VACUUM may
	// reassign. Rebuild the message index using the trigger's visibility rule.
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, statement := range []string{
		"INSERT INTO messages_fts(messages_fts) VALUES('delete-all')",
		"INSERT INTO messages_fts(rowid,content,kind) SELECT rowid,content,kind FROM messages WHERE visibility='transcript' AND (kind!='draft' OR draft_status='committed')",
		"INSERT INTO evidence_fts(evidence_fts) VALUES('rebuild')",
	} {
		if _, err = tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("reconcile recovery search index: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	checkpoint, err := checkpointDatabase(ctx, database.writer, WALCheckpointTruncate)
	if err != nil {
		return err
	}
	if !checkpoint.Complete() {
		return errors.New("recovery compaction awaits active database readers")
	}
	_, err = database.ExecContext(ctx, "UPDATE recovery_storage SET state='complete' WHERE owner=?", key)
	return err
}
