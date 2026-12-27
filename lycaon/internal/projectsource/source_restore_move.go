package projectsource

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// Only an Undo of an agent discard consumes a recovery slot. Retained
// manifests and the operating system Trash have no such moving record.
func usesRecoveryMove(plan *sourceMutationPlan) bool {
	return plan.Kind == sourcePlanRestore && (plan.EntryRecoveryKey != "" ||
		(plan.Disposal == sourceDisposalDiscard && plan.NativeTrash != nil))
}

func matchingRecoveryMove(restore *sourceMutationPlan, row *sourceMutationRow) bool {
	return row != nil && restore.Kind == sourcePlanRestore && restore.NativeTrash != nil && restore.HistoryTransition == "undo" &&
		validRecoveryMove(row) && validRecoveryReceipt(restore, row.ID) && moveHistoryID(row) == restore.HistoryEntryID &&
		(row.ID == restore.HistoryEntryID || row.Plan.HistoryTransition == "redo") &&
		row.ProjectID == restore.ProjectID && row.Plan.RootID == restore.RootID &&
		row.Plan.Path == restore.Path &&
		row.Plan.NativeTrash.Receipt == restore.NativeTrash.Receipt
}

// A copy being restored, already put back or already reclaimed is
// outside the set that history and quota can release.
func (t *sourceTrashRecovery) canRetire() bool {
	return t.PuttingBack == "" && !t.PutBack && !t.Reclaimed
}

type restoreRefused struct{ error }

type restoreStep uint8

const (
	startRestore restoreStep = iota
	keepAfterRefusal
	completeRestore
)

// The caller holds the journal lock or a write transaction. Return a
// detached move so an aborted transition cannot change the stored receipt.
func nextRecoveryMove(restore *sourceMutationRow, step restoreStep, load func(string) (*sourceMutationRow, error)) (*sourceMutationRow, bool, error) {
	if restore.Plan.NativeTrash == nil {
		return nil, false, ErrSourceHistoryChanged
	}
	move, err := load(restore.Plan.NativeTrash.RecoveryKey)
	if err != nil {
		return nil, false, err
	}
	if !matchingRecoveryMove(&restore.Plan, move) {
		return nil, false, ErrSourceHistoryChanged
	}
	trash := *move.Plan.NativeTrash
	if trash.PutBack || trash.Reclaiming || trash.Reclaimed {
		return nil, false, ErrSourceHistoryChanged
	}
	kept := trash.PuttingBack == ""
	switch step {
	case startRestore:
		if !kept && trash.PuttingBack != restore.ID {
			previous, err := load(trash.PuttingBack)
			if err != nil {
				return nil, false, err
			}
			// Only terminal operations can expire. A new Undo may take
			// over their claim, but cannot release it on a later refusal.
			if previous != nil && (previous.Status != SourceMutationFailed && previous.Status != SourceMutationDiverged ||
				!matchingRecoveryMove(&previous.Plan, move)) {
				return nil, false, ErrSourceHistoryChanged
			}
		}
		trash.PuttingBack = restore.ID
	case keepAfterRefusal, completeRestore:
		if trash.PuttingBack != restore.ID {
			return nil, false, ErrSourceHistoryChanged
		}
		trash.PuttingBack, trash.PutBack = "", step == completeRestore
	default:
		return nil, false, ErrSourceHistoryChanged
	}
	next := *move
	next.Plan.NativeTrash = &trash
	return &next, kept, nil
}

func (s *SourceMutationJournal) loadMoveLocked(id string) (*sourceMutationRow, error) {
	return s.memory[id], nil
}

func changeRecoveryMoveTx(ctx context.Context, tx *sql.Tx, restore *sourceMutationRow, step restoreStep) (bool, error) {
	move, kept, err := nextRecoveryMove(restore, step, func(id string) (*sourceMutationRow, error) {
		row, _, err := loadSourceMutation(ctx, tx, id)
		return row, err
	})
	if err != nil {
		return false, err
	}
	raw, err := json.Marshal(move.Plan.NativeTrash)
	if err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE source_mutations SET plan_json=json_set(plan_json,'$.native_trash',json(?)) WHERE id=?`, string(raw), move.ID)
	if err != nil {
		return false, err
	}
	if count, err := result.RowsAffected(); err != nil {
		return false, err
	} else if count != 1 {
		return false, ErrSourceHistoryChanged
	}
	return kept, nil
}

// Start and refusal pair the restore status with the move. Success instead
// joins the transaction that commits history and attribution.
func (s *SourceMutationJournal) recordRestoreStep(ctx context.Context, row *sourceMutationRow, step restoreStep) (bool, error) {
	next := *row
	next.Plan.EffectStarted = true
	next.UpdatedAt = time.Now().UTC()
	if s.db == nil {
		s.stateMu.Lock()
		defer s.stateMu.Unlock()
		if s.memory[row.ID] == nil {
			return false, ErrSourceHistoryChanged
		}
		move, kept, err := nextRecoveryMove(&next, step, s.loadMoveLocked)
		if err != nil {
			return false, err
		}
		s.memory[move.ID], s.memory[row.ID] = move, &next
		*row = next
		return kept, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := updateSourceMutation(ctx, tx, &next); err != nil {
		return false, err
	}
	kept, err := changeRecoveryMoveTx(ctx, tx, &next, step)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	*row = next
	return kept, nil
}
