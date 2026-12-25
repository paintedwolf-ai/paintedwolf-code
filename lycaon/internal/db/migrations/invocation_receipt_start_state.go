package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"math"
	"strings"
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
	columns, err := tableColumns(ctx, tx, "invocation_receipts")
	if err != nil {
		return err
	}
	triggers, err := suspendTriggers(ctx, tx, "invocation_receipts")
	if err != nil {
		return err
	}
	views, err := suspendViews(ctx, tx)
	if err != nil {
		return err
	}
	var ddl string
	if err := tx.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name='invocation_receipts'`).Scan(&ddl); err != nil {
		return err
	}
	tail, err := replaceOnce(ddl[strings.IndexByte(ddl, '('):], invocationReceiptInvokedReleased, invocationReceiptInvokedNext)
	if err != nil {
		return err
	}
	if tail, err = replaceOnce(tail, invocationReceiptSettledAt, invocationReceiptStartCheck); err != nil {
		return err
	}
	indexes, err := tableIndexes(ctx, tx, "invocation_receipts")
	if err != nil {
		return err
	}
	statement := fmt.Sprintf(string(invocationReceiptStartStateRebuildSQL),
		"invocation_receipts_rebuild", "invocation_receipts", tail,
		strings.Join(columns, ", "), invocationReceiptOwnerBackfill)
	if _, err := tx.ExecContext(ctx, statement); err != nil {
		return fmt.Errorf("rebuild invocation_receipts: %w", err)
	}
	return restoreSchemaObjects(ctx, tx, append(append(indexes, views...), triggers...))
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
