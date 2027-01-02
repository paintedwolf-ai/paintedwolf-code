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

//go:embed recovery_format.go
var recoveryFormatImplementation []byte

//go:embed checkpoint_decision_stamps.sql
var checkpointDecisionStampsSQL []byte

var checkpointDecisionStampsRetirement = Retirement{
	Table:   "checkpoint_decision_stamps",
	Capture: "SELECT session_id, tool_call_id, decision_json, created_at FROM checkpoint_decision_stamps WHERE decision_json != '' ORDER BY session_id, tool_call_id",
	Rebuild: "SELECT session_id, tool_call_id, decision_json, created_at FROM checkpoint_decision_stamps ORDER BY session_id, tool_call_id",
}

// RecoveryFormat adds the recovery storage marker table.
func RecoveryFormat() Part { return sqlPart(recoveryFormatSQL, recoveryStorageWriteBytes) }

// ProgressVerification adds progress verification storage.
func ProgressVerification() Part { return sqlPart(progressVerificationSQL, recoveryStorageWriteBytes) }

// PythonReceipts adds the records of Python programs: their receipts, and the
// changes they settle.
func PythonReceipts() Part { return sqlPart(pythonReceiptsSQL, recoveryStorageWriteBytes) }

// CheckpointDecisionStamps keeps every waiting decision of a call, not only
// the newest one.
func CheckpointDecisionStamps() Part {
	source := append(append([]byte{}, recoveryFormatImplementation...), checkpointDecisionStampsSQL...)
	return Part{
		Source:        source,
		RebuildTables: true,
		Apply:         applyCheckpointDecisionStamps,
		Writes:        func(context.Context, DBTX, uint64) (uint64, error) { return recoveryStorageWriteBytes, nil },
	}
}

func applyCheckpointDecisionStamps(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, string(checkpointDecisionStampsSQL)); err != nil {
		return err
	}
	if err := DropReleased(ctx, tx, "source-manifests-and-command-records", checkpointDecisionStampsRetirement); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `ALTER TABLE checkpoint_decision_stamps_new RENAME TO checkpoint_decision_stamps`)
	return err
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
