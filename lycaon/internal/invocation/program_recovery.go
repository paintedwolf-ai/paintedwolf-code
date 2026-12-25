package invocation

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
)

// InterruptPrograms records host loss without retrying an interpreter or calling
// an external producer. Completed child rows are untouched. An unfinished reached
// admission may already have realized authority, even before the owner marker.
func (r *SQLRecorder) InterruptPrograms(ctx context.Context, sessionID, detailReference string) (int64, error) {
	if r == nil || r.database == nil {
		return 0, fmt.Errorf("invocation recorder is not configured")
	}
	if sessionID == "" || detailReference == "" {
		return 0, fmt.Errorf("interruption requires session and retained recovery detail")
	}
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	count, err := interruptProgramRows(ctx, tx, sessionID, detailReference, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

// InterruptProgram reconciles one open program and any unsettled progress row
// after a settlement failure without affecting other programs in the session.
func (r *SQLRecorder) InterruptProgram(ctx context.Context, sessionID, programID, detailReference string) error {
	if r == nil || r.database == nil {
		return fmt.Errorf("invocation recorder is not configured")
	}
	if sessionID == "" || programID == "" || detailReference == "" {
		return fmt.Errorf("program interruption requires session, program and retained recovery detail")
	}
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	at := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE invocation_program_progress SET state='unknown',detail_ref=?,settled_at=? WHERE program_id=? AND session_id=? AND state='running'`, detailReference, at, programID, sessionID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE invocation_program_publications SET state='abandoned' WHERE program_id=? AND session_id=? AND state='preparing'`, programID, sessionID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, interruptProgramSQL, detailReference, at, programID, sessionID)
	if err != nil {
		return err
	}
	if err := oneProgramTransition(result); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	notifySettled(ctx, programID)
	return nil
}

// interruptProgramRows shares the parent's writer transaction. A parent receipt
// is itself durable recovery detail when boot has no separate output body.
func interruptProgramRows(ctx context.Context, tx db.DBTX, sessionID, detailReference, at string) (int64, error) {
	detail := `CASE WHEN ?='' THEN 'invocation:'||parent_receipt_id ELSE ? END`
	_, err := tx.ExecContext(ctx, `UPDATE invocation_program_executions SET state='interrupted',status_code=NULL,host_stop_code='TOOL_OWNER_INTERRUPTED',output_publishable=0,complete=0,publication_eligible=0,effect_certainty='unknown',detail_ref=COALESCE((SELECT `+detail+interruptExecutionRowsSQL, detailReference, detailReference, at, sessionID, sessionID)
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE invocation_program_progress SET state='unknown',detail_ref=COALESCE((SELECT `+detail+` FROM invocation_programs p WHERE p.id=program_id),''),settled_at=? WHERE state='running' AND (?='' OR session_id=?)`, detailReference, detailReference, at, sessionID, sessionID)
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE invocation_program_publications SET state='abandoned' WHERE state='preparing' AND (?='' OR session_id=?)`, sessionID, sessionID)
	if err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE invocation_programs SET state='interrupted',status_code=NULL,stop_code='TOOL_OWNER_INTERRUPTED',detail_ref=`+detail+interruptProgramRowsSQL, detailReference, detailReference, at, sessionID, sessionID)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// interruptModelAndPrograms never permits automatic whole-program replay after
// restart. Existing nonprogram receipts retain their original retry semantics.
func (r *SQLRecorder) interruptModelAndPrograms(ctx context.Context, sessionID string) (int64, error) {
	tx, err := r.database.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	at := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err = interruptProgramRows(ctx, tx, sessionID, "", at); err != nil {
		return 0, err
	}
	queries := db.New(tx)
	var count int64
	if sessionID == "" {
		count, err = queries.InterruptRunningInvocationReceipts(ctx, nullableString(at))
	} else {
		count, err = queries.InterruptRunningSessionInvocationReceipts(ctx, db.InterruptRunningSessionInvocationReceiptsParams{SettledAt: nullableString(at), SessionID: sessionID})
	}
	if err != nil {
		return 0, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE invocation_receipts SET failure_retryable=0 WHERE status='interrupted' AND (?='' OR session_id=?) AND id IN (SELECT parent_receipt_id FROM invocation_programs)`, sessionID, sessionID)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return count, nil
}

// MarkUntaken records only known syntax proven untaken by the evaluator. It
// cannot erase a reached node, or enumerate future loop executions.
func (r *SQLRecorder) MarkUntaken(ctx context.Context, programID, nodeID string) error {
	if r == nil || r.database == nil {
		return fmt.Errorf("invocation recorder is not configured")
	}
	result, err := r.database.ExecContext(ctx, markUntakenSQL, programID, nodeID)
	if err != nil {
		return err
	}
	return oneProgramTransition(result)
}

//go:embed mark_untaken.sql
var markUntakenSQL string

//go:embed interrupt_program.sql
var interruptProgramSQL string

//go:embed interrupt_program_rows.sql
var interruptProgramRowsSQL string

//go:embed interrupt_execution_rows.sql
var interruptExecutionRowsSQL string
