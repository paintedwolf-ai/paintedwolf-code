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

	invocationMessageHasObject = `tool_result_json IS NOT NULL
		AND tool_result_json != ''
		AND json_valid(tool_result_json)
		AND json_type(tool_result_json, '$.invocation') = 'object'`
	invocationReceiptNeedsBackfillPre  = `(r.status = 'running' OR (r.status = 'interrupted' AND r.invoked = 0) OR r.failure_code = 'TOOL_OWNER_INTERRUPTED')`
	invocationReceiptNeedsBackfillPost = `(r.invoked IS NULL OR r.failure_code = 'TOOL_OWNER_INTERRUPTED')`
	invocationOrphanNeedsBackfill      = `((json_extract(tool_result_json, '$.invocation.status') = 'interrupted' AND json_type(tool_result_json, '$.invocation.invoked') = 'false') OR json_extract(tool_result_json, '$.invocation.failure.code') = 'TOOL_OWNER_INTERRUPTED')`
)

func applyInvocationReceiptStartState(ctx context.Context, tx *sql.Tx) error {
	err := rebuildTableWithBackfill(ctx, tx, "invocation_receipts", invocationReceiptStartStateRebuildSQL, invocationReceiptOwnerBackfill, func(tail string) (string, error) {
		var replaceErr error
		if tail, replaceErr = replaceOnce(tail, invocationReceiptInvokedReleased, invocationReceiptInvokedNext); replaceErr != nil {
			return "", replaceErr
		}
		return replaceOnce(tail, invocationReceiptSettledAt, invocationReceiptStartCheck)
	})
	if err != nil {
		return err
	}
	return backfillToolResultInvocations(ctx, tx)
}

func backfillToolResultInvocations(ctx context.Context, tx *sql.Tx) error {
	const matchedInvokedExpr = `CASE
		WHEN (SELECT r.invoked IS NULL FROM invocation_receipts r WHERE r.id = json_extract(messages.tool_result_json, '$.invocation.id'))
		THEN json_set(json_remove(tool_result_json, '$.invocation.invoked'), '$.invocation.owner_started', json('true'))
		ELSE tool_result_json
	END`
	if _, err := tx.ExecContext(ctx, `
		UPDATE messages
		SET tool_result_json = CASE
			WHEN (SELECT r.failure_code FROM invocation_receipts r WHERE r.id = json_extract(messages.tool_result_json, '$.invocation.id')) = 'TOOL_OWNER_INTERRUPTED'
			 AND json_type(tool_result_json, '$.invocation.failure') = 'object'
			THEN json_set(
				`+matchedInvokedExpr+`,
				'$.invocation.failure.retryable',
				CASE WHEN (SELECT r.failure_retryable FROM invocation_receipts r WHERE r.id = json_extract(messages.tool_result_json, '$.invocation.id')) = 1
					THEN json('true') ELSE json('false') END
			)
			ELSE `+matchedInvokedExpr+`
		END
		WHERE `+invocationMessageHasObject+`
		  AND json_type(tool_result_json, '$.invocation.id') = 'text'
		  AND EXISTS (
			  SELECT 1 FROM invocation_receipts r
			  WHERE r.id = json_extract(messages.tool_result_json, '$.invocation.id')
				AND `+invocationReceiptNeedsBackfillPost+`
		  )`); err != nil {
		return fmt.Errorf("backfill matched tool result invocations: %w", err)
	}
	const orphanInvokedExpr = `CASE
		WHEN json_extract(tool_result_json, '$.invocation.status') = 'interrupted'
		 AND json_type(tool_result_json, '$.invocation.invoked') = 'false'
		THEN json_set(json_remove(tool_result_json, '$.invocation.invoked'), '$.invocation.owner_started', json('true'))
		ELSE tool_result_json
	END`
	if _, err := tx.ExecContext(ctx, `
		UPDATE messages
		SET tool_result_json = CASE
			WHEN json_extract(tool_result_json, '$.invocation.failure.code') = 'TOOL_OWNER_INTERRUPTED'
			 AND json_type(tool_result_json, '$.invocation.failure') = 'object'
			THEN json_set(
				`+orphanInvokedExpr+`,
				'$.invocation.failure.retryable',
				CASE WHEN json_extract(tool_result_json, '$.invocation.recovery_policy') = 'none'
					THEN json('true') ELSE json('false') END
			)
			ELSE `+orphanInvokedExpr+`
		END
		WHERE `+invocationMessageHasObject+`
		  AND `+invocationOrphanNeedsBackfill+`
		  AND (
			  json_type(tool_result_json, '$.invocation.id') != 'text'
			  OR NOT EXISTS (
				  SELECT 1 FROM invocation_receipts r
				  WHERE r.id = json_extract(messages.tool_result_json, '$.invocation.id')
			  )
		  )`); err != nil {
		return fmt.Errorf("backfill orphaned interrupted tool result invocations: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM compaction_views WHERE instr(view_json, '"interrupted"') > 0 OR instr(view_json, '"TOOL_OWNER_INTERRUPTED"') > 0`); err != nil {
		return fmt.Errorf("invalidate interrupted compaction views: %w", err)
	}
	return nil
}

func invocationReceiptStartStateWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var pages uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name = 'invocation_receipts' AND s.type IN ('table', 'index')`).Scan(&pages); err != nil {
		return 0, err
	}
	var msgBytes uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(length(CAST(tool_result_json AS BLOB)) + 4096), 0)
		FROM messages
		WHERE `+invocationMessageHasObject+`
		  AND (
			  (json_type(tool_result_json, '$.invocation.id') = 'text' AND EXISTS (
				  SELECT 1 FROM invocation_receipts r
				  WHERE r.id = json_extract(messages.tool_result_json, '$.invocation.id')
					AND `+invocationReceiptNeedsBackfillPre+`
			  ))
			  OR (
				  `+invocationOrphanNeedsBackfill+`
				  AND (
					  json_type(tool_result_json, '$.invocation.id') != 'text'
					  OR NOT EXISTS (
						  SELECT 1 FROM invocation_receipts r
						  WHERE r.id = json_extract(messages.tool_result_json, '$.invocation.id')
					  )
				  )
			  )
		  )`).Scan(&msgBytes); err != nil {
		return 0, err
	}
	if pages > (math.MaxUint64-(1<<20))/16 {
		return 0, fmt.Errorf("invocation receipt start state write estimate overflows")
	}
	total := 16*pages + (1 << 20)
	if msgBytes > (math.MaxUint64-total)/4 {
		return 0, fmt.Errorf("invocation receipt start state message write estimate overflows")
	}
	return total + 4*msgBytes, nil
}
