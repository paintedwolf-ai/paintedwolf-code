package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

const (
	recoveryFormatTargetShape = "1fe4043482d6b0a6001bdef9c4acf665207fb04683965edc5c95045bde8fa857"
	recoveryFormatChecksum    = "8e2729a84d8c2854b55a89011a63c9329daae37e6015f3d75a8076104178b58d"
	recoveryStorageWriteBytes = 1 << 20
)

//go:embed recovery_format.sql
var recoveryFormatSQL []byte

//go:embed recovery_format_ask_latch.sql
var recoveryFormatAskLatchSQL []byte

//go:embed recovery_format_window_coverage.sql
var recoveryFormatWindowCoverageSQL []byte

//go:embed recovery_format.go
var recoveryFormatSourceCode []byte

// RecoveryFormatSource identifies the frozen 1.0.3-rc2 archive before sealing.
func RecoveryFormatSource() Baseline {
	return Baseline{Revision: 5, Shape: "16a84cf618f8a79c463a703418068a284f9455e8d14d9b90d1f634bc5da5f6d5"}
}

// ComposedRecoveryFormatSource identifies the composed revision 5 produced by
// the released route before the recovery-format marker is installed.
func ComposedRecoveryFormatSource() Baseline {
	return Baseline{Revision: 5, Shape: "9f3267ea0f7230abaf710b0a76563bff2fbac87f91671f5ba5f9e2fa4d089081"}
}

func formatSQL(source []byte, writeBytes uint64) Part {
	return Part{
		Source: source,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(source))
			return err
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return writeBytes, nil },
	}
}

func frozenRCProgressRows() Part {
	return Part{
		Source: append(append(append([]byte(nil), sessionProgressRowsSource...), sessionProgressRowTablesSQL...), recoveryFormatSourceCode...),
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			// Keep the existing document version and convert text to the
			// current ordered row identities. UUIDs were specific to RC clients.
			if err := backfillProgressRows(ctx, tx); err != nil {
				return err
			}
			if err := DropReleased(ctx, tx, "source-manifests-and-command-records", sessionProgressContentRetirement); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `ALTER TABLE session_progress DROP COLUMN item_ids_json`)
			return err
		},
	}
}

func frozenRCWindowCoverage() Part {
	coverage := CommandWindowCoverage()
	return Part{
		Source: append(append(append([]byte(nil), coverage.Source...), recoveryFormatWindowCoverageSQL...), recoveryFormatSourceCode...),
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `ALTER TABLE source_command_window_coverage RENAME TO rc_window_coverage`); err != nil {
				return err
			}
			if err := coverage.Apply(ctx, tx); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, string(recoveryFormatWindowCoverageSQL))
			return err
		},
	}
}
