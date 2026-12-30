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

// RecoveryFormat adds the recovery storage marker table.
func RecoveryFormat() Part { return sqlPart(recoveryFormatSQL, recoveryStorageWriteBytes) }

// ProgressVerification adds progress verification storage.
func ProgressVerification() Part { return sqlPart(progressVerificationSQL, recoveryStorageWriteBytes) }

// PythonReceipts adds the records of Python programs: their receipts, and the
// changes they settle.
func PythonReceipts() Part { return sqlPart(pythonReceiptsSQL, recoveryStorageWriteBytes) }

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
