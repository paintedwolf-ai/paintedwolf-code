package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"
)

//go:embed scan_finding_ledger_view.sql
var scanFindingLedgerViewSQL []byte

//go:embed scan_finding_ledger_view.go
var scanFindingLedgerViewImplementation []byte

const scanFindingLedgerLeftCoverageColumn = "left_coverage TEXT NOT NULL DEFAULT ''"
const scanFindingLedgerLeftCoverageConstrained = "left_coverage TEXT NOT NULL DEFAULT '' CHECK (left_coverage = '' OR left_coverage IN (\n" +
	"        -- codegen:ScanCoverageStatus:start\n" +
	"        'complete', 'bounded', 'partial', 'unavailable'\n" +
	"        -- codegen:ScanCoverageStatus:end\n" +
	"    ))"

// ScanFindingLedgerView constrains scan_finding_ledger.left_coverage to
// declared coverage values (plus empty for legacy/absent values) and replaces
// the fallback ELSE 'unverified' arm in scan_finding_ledger_view with explicit
// coverage status cases so ledger_state can never evaluate to NULL.
func ScanFindingLedgerView() Part {
	src := make([]byte, 0, len(scanFindingLedgerViewImplementation)+len(scanFindingLedgerViewSQL))
	src = append(src, scanFindingLedgerViewImplementation...)
	src = append(src, scanFindingLedgerViewSQL...)
	return Part{
		Source:        src,
		RebuildTables: true,
		Apply:         applyScanFindingLedgerView,
		Validate:      validateScanFindingLedgerView,
	}
}

func applyScanFindingLedgerView(ctx context.Context, tx *sql.Tx) error {
	var bad string
	err := tx.QueryRowContext(ctx, `SELECT left_coverage FROM scan_finding_ledger
		WHERE left_coverage != '' AND left_coverage NOT IN ('complete', 'bounded', 'partial', 'unavailable')
		LIMIT 1`).Scan(&bad)
	if err == nil {
		return fmt.Errorf("scan_finding_ledger: unknown left_coverage %q", bad)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	var ddl string
	if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name='scan_finding_ledger'`).Scan(&ddl); err != nil {
		return err
	}
	if !strings.Contains(ddl, "CHECK (left_coverage") {
		triggers, err := suspendTriggers(ctx, tx, "scan_finding_ledger")
		if err != nil {
			return err
		}
		views, err := suspendViews(ctx, tx)
		if err != nil {
			return err
		}
		if err := rebuildTable(ctx, tx, "scan_finding_ledger", func(tail string) (string, error) {
			return replaceOnce(tail, scanFindingLedgerLeftCoverageColumn, scanFindingLedgerLeftCoverageConstrained)
		}); err != nil {
			return fmt.Errorf("rebuild scan_finding_ledger left_coverage check: %w", err)
		}
		if err := restoreSchemaObjects(ctx, tx, append(views, triggers...)); err != nil {
			return err
		}
	}

	_, err = tx.ExecContext(ctx, string(scanFindingLedgerViewSQL))
	return err
}

func validateScanFindingLedgerView(ctx context.Context, tx *sql.Tx) error {
	var nullCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM scan_finding_ledger_view WHERE ledger_state IS NULL`).Scan(&nullCount); err != nil {
		return err
	}
	if nullCount != 0 {
		return fmt.Errorf("scan_finding_ledger_view: %d rows with NULL ledger_state", nullCount)
	}
	return nil
}
