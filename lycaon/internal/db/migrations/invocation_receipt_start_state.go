package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"math"
)

//go:embed invocation_receipt_start_state.go
var invocationReceiptStartStateImplementation []byte

//go:embed invocation_receipt_start_state_rebuild.sql
var invocationReceiptStartStateRebuildSQL []byte

// InvocationReceiptStartState rebuilds invocation_receipts with owner_started
// and a nullable invoked column so interrupted calls that started can record
// unknown execution state.
func InvocationReceiptStartState() Part {
	return Part{
		Source:        append(append(append([]byte{}, invocationReceiptStartStateImplementation...), invocationReceiptStartStateRebuildSQL...), tableRebuildImplementation...),
		RebuildTables: true,
		Writes:        invocationReceiptStartStateWrites,
		Apply:         applyInvocationReceiptStartState,
	}
}

const (
	invocationReceiptInvokedReleased = "invoked INTEGER NOT NULL DEFAULT 0 CHECK (invoked IN (0,1)),"
	invocationReceiptInvokedNext     = "owner_started INTEGER NOT NULL DEFAULT 0 CHECK (owner_started IN (0,1)),\n    invoked INTEGER CHECK (invoked IN (0,1)),"
	invocationReceiptSettledAt       = "settled_at TEXT,"
	invocationReceiptStartCheck      = "settled_at TEXT,\n    CHECK (invoked IS NOT NULL OR owner_started = 1),"
	invocationReceiptOwnerBackfill   = "CASE WHEN invoked = 1 OR status = 'running' OR (status = 'interrupted' AND invoked = 0) THEN 1 ELSE 0 END"
)

func applyInvocationReceiptStartState(ctx context.Context, tx *sql.Tx) error {
	return rebuildTableWithBackfill(ctx, tx, "invocation_receipts", invocationReceiptStartStateRebuildSQL, invocationReceiptOwnerBackfill, func(tail string) (string, error) {
		var err error
		if tail, err = replaceOnce(tail, invocationReceiptInvokedReleased, invocationReceiptInvokedNext); err != nil {
			return "", err
		}
		return replaceOnce(tail, invocationReceiptSettledAt, invocationReceiptStartCheck)
	})
}

func invocationReceiptStartStateWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var pages uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name = 'invocation_receipts' AND s.type IN ('table', 'index')`).Scan(&pages); err != nil {
		return 0, err
	}
	if pages > (math.MaxUint64-(1<<20))/16 {
		return 0, fmt.Errorf("invocation receipt start state write estimate overflows")
	}
	return 16*pages + (1 << 20), nil
}
