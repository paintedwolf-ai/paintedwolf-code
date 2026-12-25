package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

// recoveryStorageWriteBytes bounds a part that adds empty tables, columns with
// constant defaults or small backfills.
const recoveryStorageWriteBytes = 1 << 20

//go:embed recovery_format.sql
var recoveryFormatSQL []byte

//go:embed progress_verification.sql
var progressVerificationSQL []byte

//go:embed python_receipts.sql
var pythonReceiptsSQL []byte

//go:embed checkpoint_decision_stamps.sql
var checkpointDecisionStampsSQL []byte

// RecoveryFormat adds the recovery storage marker table.
func RecoveryFormat() Part { return sqlPart(recoveryFormatSQL, recoveryStorageWriteBytes) }

// ProgressVerification adds progress verification storage.
func ProgressVerification() Part { return sqlPart(progressVerificationSQL, recoveryStorageWriteBytes) }

// PythonReceipts adds the python_receipts table.
func PythonReceipts() Part { return sqlPart(pythonReceiptsSQL, recoveryStorageWriteBytes) }

// CheckpointDecisionStamps keeps every waiting decision of a call, not only
// the newest one.
func CheckpointDecisionStamps() Part {
	return sqlPart(checkpointDecisionStampsSQL, recoveryStorageWriteBytes)
}

func sqlPart(source []byte, writeBytes uint64) Part {
	return Part{
		Source: source,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(source))
			return err
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return writeBytes, nil },
	}
}
