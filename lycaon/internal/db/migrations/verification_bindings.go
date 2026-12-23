package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed verification_bindings.sql
var verificationBindingsSQL []byte

// VerificationBindings adds durable admission bindings and idempotent
// verification settlement records for command and verify programs.
func VerificationBindings() Part {
	return Part{
		Source: verificationBindingsSQL,
		Writes: func(context.Context, DBTX, uint64) (uint64, error) {
			return 1 << 20, nil
		},
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(verificationBindingsSQL))
			return err
		},
	}
}
