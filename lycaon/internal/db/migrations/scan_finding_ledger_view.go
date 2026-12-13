package migrations

import (
	"context"
	"database/sql"
	_ "embed"
)

//go:embed scan_finding_ledger_view.sql
var scanFindingLedgerViewSQL []byte

// ScanFindingLedgerView replaces the fallback ELSE 'unverified' arm in
// scan_finding_ledger_view with explicit coverage status cases.
func ScanFindingLedgerView() Part {
	return Part{
		Source: scanFindingLedgerViewSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(scanFindingLedgerViewSQL))
			return err
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) { return 0, nil },
	}
}
