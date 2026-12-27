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
		kept, err := s.recordRestoreLocked(&next, step)
		if err != nil {
			return false, err
		}
		*row = next
		return kept, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	kept, err := recordRestoreTx(ctx, tx, &next, step)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	*row = next
	return kept, nil
}

func (s *SourceMutationJournal) recordRestoreLocked(next *sourceMutationRow, step restoreStep) (bool, error) {
	if s.memory[next.ID] == nil {
		return false, ErrSourceHistoryChanged
	}
	move, kept, err := nextRecoveryMove(next, step, s.loadMoveLocked)
	if err != nil {
		return false, err
	}
	s.memory[move.ID], s.memory[next.ID] = move, next
	return kept, nil
}

func recordRestoreTx(ctx context.Context, tx *sql.Tx, next *sourceMutationRow, step restoreStep) (bool, error) {
	if err := updateSourceMutation(ctx, tx, next); err != nil {
		return false, err
	}
	return changeRecoveryMoveTx(ctx, tx, next, step)
}

// A published copy has left its slot even when the destination changed.
// Close the move and withdraw the stale Undo together, without offering Redo.
func (s *sourceSettlement) divergePublishedRestore(ctx context.Context, row *sourceMutationRow) error {
	next := *row
	next.Status, next.Error, next.UpdatedAt = SourceMutationDiverged, ErrSourceMutationDiverged.Error(), time.Now().UTC()
	if s.db == nil {
		s.History.stateMu.Lock()
		defer s.History.stateMu.Unlock()
		s.Journal.stateMu.Lock()
		defer s.Journal.stateMu.Unlock()
		if _, err := s.Journal.recordRestoreLocked(&next, completeRestore); err != nil {
			return err
		}
		s.History.markUnavailableLocked(next.ProjectID, next.Plan.HistoryEntryID, "applied")
		*row = next
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := recordRestoreTx(ctx, tx, &next, completeRestore); err != nil {
		return err
	}
	if err := markHistoryUnavailable(ctx, tx, next.ProjectID, next.Plan.HistoryEntryID, "applied"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	*row = next
	return nil
}
