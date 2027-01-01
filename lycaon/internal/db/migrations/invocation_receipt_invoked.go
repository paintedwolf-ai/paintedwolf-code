package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"math"
)

//go:embed invocation_receipt_invoked.go
var invocationReceiptInvokedImplementation []byte

//go:embed invocation_receipt_invoked.sql
var invocationReceiptInvokedSQL []byte

const (
	receiptInvokedReleased = "invoked INTEGER NOT NULL DEFAULT 0 CHECK (invoked IN (0,1)),"
	receiptInvokedNullable = "invoked INTEGER CHECK (invoked IN (0,1)),"
)

// InvocationReceiptInvoked lets a receipt state that the host does not know
// whether its tool ran. Released builds recorded 0 for a call that was cut off
// at any point and offered it for a repeat.
func InvocationReceiptInvoked() Part {
	return Part{
		Source:        append(append(append(append([]byte{}, invocationReceiptInvokedImplementation...), invocationReceiptInvokedSQL...), tableRebuildImplementation...), outsideRebuildSQL...),
		RebuildTables: true,
		Writes:        invocationReceiptInvokedWrites,
		Apply:         applyInvocationReceiptInvoked,
	}
}

func applyInvocationReceiptInvoked(ctx context.Context, tx *sql.Tx) error {
	triggers, err := suspendTriggers(ctx, tx, "invocation_receipts")
	if err != nil {
		return err
	}
	views, err := suspendViews(ctx, tx)
	if err != nil {
		return err
	}
	if err := rebuildTable(ctx, tx, "invocation_receipts", func(tail string) (string, error) {
		return replaceOnce(tail, receiptInvokedReleased, receiptInvokedNullable)
	}); err != nil {
		return fmt.Errorf("rebuild invocation receipts: %w", err)
	}
	if err := restoreSchemaObjects(ctx, tx, append(views, triggers...)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, string(invocationReceiptInvokedSQL)); err != nil {
		return fmt.Errorf("restate interrupted calls: %w", err)
	}
	return nil
}

// Charge the rebuilt receipts table with its indexes and each tool result that
// holds a copy of an interrupted receipt.
func invocationReceiptInvokedWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var pages uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name = 'invocation_receipts' AND s.type IN ('table', 'index')`).Scan(&pages); err != nil {
		return 0, err
	}
	var results uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(length(CAST(tool_result_json AS BLOB)) + 4096), 0)
		FROM messages WHERE `+interruptedResultRows).Scan(&results); err != nil {
		return 0, err
	}
	const base = 1 << 20
	if pages > (math.MaxUint64-base)/32 || results > (math.MaxUint64-base)/32 {
		return 0, fmt.Errorf("invocation receipt write estimate overflows")
	}
	return 16*pages + 4*results + base, nil
}

const interruptedResultRows = `json_valid(tool_result_json)
	AND json_extract(tool_result_json, '$.invocation.status') IN ('running', 'interrupted')`
