package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed command_completions.sql
var commandCompletionsSQL []byte

// CommandCompletions retains terminal process facts for exact-handle delivery.
func CommandCompletions() Part {
	return Part{Source: commandCompletionsSQL, Writes: func(context.Context, DBTX, uint64) (uint64, error) {
		return 2 * 65536, nil
	}, Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, string(commandCompletionsSQL))
		return err
	}}
}
