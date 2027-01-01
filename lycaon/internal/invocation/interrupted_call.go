package invocation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// whetherProgramRan states whether a command ran, from how far its program came: true
// once the program gave its answer, false while nothing in it had begun, and
// nil when it was cut off after that. Progress that a refused command recorded
// does not make it a command that ran.
func whetherProgramRan(state api.CommandProgramState, commandBegan, progressBegan bool) *bool {
	switch state {
	case api.CommandProgramStateCompleted, api.CommandProgramStateFailed:
		return new(true)
	case api.CommandProgramStateRejected:
		return new(commandBegan)
	case api.CommandProgramStateRunning, api.CommandProgramStateWaiting, api.CommandProgramStateInterrupted:
	}
	if commandBegan || progressBegan {
		return nil
	}
	return new(false)
}

// InterruptedCallFacts are the policy facts about a call that was cut off. A nil
// ran means that the host cannot tell how much of it ran.
func InterruptedCallFacts(tool string, ran *bool) map[string]any {
	switch {
	case ran == nil:
		return map[string]any{"tool": tool, "call_run_unknown": true}
	case *ran:
		return map[string]any{"tool": tool, "call_result_lost": true}
	default:
		return map[string]any{"tool": tool, "call_did_not_run": true}
	}
}

// InterruptedRun states whether a call that was cut off ran. handedOver is
// whether its tool had received it; if not, it did not run.
func InterruptedRun(ctx context.Context, recorder Recorder, receipt *api.InvocationReceipt, handedOver bool) *bool {
	if !handedOver {
		return new(false)
	}
	if recorder == nil || receipt == nil {
		return nil
	}
	ran, err := recorder.InterruptedCallRan(context.WithoutCancel(ctx), receipt.ID)
	if err != nil {
		slog.WarnContext(ctx, "interrupted call's records could not be read", "receipt", receipt.ID, "error", err)
		return nil
	}
	return ran
}

// InterruptedCallRan states whether a call that was handed to its tool and then
// cut off ran. Only a command records what it began; for any other tool the
// answer is nil.
func (r *SQLRecorder) InterruptedCallRan(ctx context.Context, receiptID string) (*bool, error) {
	if r == nil || r.database == nil {
		return nil, fmt.Errorf("invocation recorder is not configured")
	}
	var program, state string
	err := r.database.QueryRowContext(ctx, `SELECT id, state FROM invocation_programs WHERE parent_receipt_id=?`, receiptID).Scan(&program, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the program of receipt %s: %w", receiptID, err)
	}
	return programRan(ctx, r.database, program, api.CommandProgramState(state))
}

func programRan(ctx context.Context, store db.DBTX, programID string, state api.CommandProgramState) (*bool, error) {
	var commandBegan, progressBegan bool
	if err := store.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM invocation_program_executions WHERE program_id=?1 AND (owner_started=1 OR owner_invoked=1)),
		EXISTS(SELECT 1 FROM invocation_program_progress WHERE program_id=?1 AND state!='rejected')`, programID).Scan(&commandBegan, &progressBegan); err != nil {
		return nil, fmt.Errorf("read what program %s began: %w", programID, err)
	}
	return whetherProgramRan(state, commandBegan, progressBegan), nil
}

// settleProgramReceipts states on each open receipt of a command what its
// program did.
func settleProgramReceipts(ctx context.Context, tx db.DBTX, sessionID string) error {
	type parent struct{ receipt, program, state string }
	var parents []parent
	rows, err := tx.QueryContext(ctx, `SELECT r.id, p.id, p.state
		FROM invocation_receipts r JOIN invocation_programs p ON p.parent_receipt_id=r.id
		WHERE r.status='running' AND r.invoked IS NULL AND (?1='' OR r.session_id=?1)`, sessionID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var next parent
		if err := rows.Scan(&next.receipt, &next.program, &next.state); err != nil {
			return err
		}
		parents = append(parents, next)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range parents {
		ran, err := programRan(ctx, tx, p.program, api.CommandProgramState(p.state))
		if err != nil {
			return err
		}
		if ran == nil {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE invocation_receipts SET invoked=? WHERE id=?`, *ran, p.receipt); err != nil {
			return err
		}
	}
	return nil
}
