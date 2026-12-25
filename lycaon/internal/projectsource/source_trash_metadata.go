package projectsource

import (
	"context"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/db"
)

// persistHistoryTrashState records what became of a retained copy, in the history
// and in its mutation together. An entry that changed since it was read reports
// ErrSourceHistoryChanged: the pass that judged it must not remove anything.
func persistHistoryTrashState(ctx context.Context, database db.Handle, entry *historyReclaimEntry) error {
	dbCtx := context.WithoutCancel(ctx)
	undoTrash, err := json.Marshal(entry.undoPlan.NativeTrash)
	if err != nil {
		return err
	}
	redoTrash, err := json.Marshal(entry.redoPlan.NativeTrash)
	if err != nil {
		return err
	}
	tx, err := database.BeginTx(dbCtx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(dbCtx, `UPDATE source_history_entries SET undo_plan_json=json_set(undo_plan_json,'$.native_trash',json(?)),
 redo_plan_json=CASE WHEN json_type(redo_plan_json,'$.native_trash')='object' THEN json_set(redo_plan_json,'$.native_trash',json(?)) ELSE redo_plan_json END
 WHERE id=? AND state=? AND updated_at=?`, string(undoTrash), string(redoTrash), entry.id, entry.state, entry.updatedAt)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed != 1 {
		return ErrSourceHistoryChanged
	}
	if _, err := tx.ExecContext(dbCtx, `UPDATE source_mutations SET plan_json=json_set(plan_json,'$.native_trash',json(?)) WHERE id=? AND json_type(plan_json,'$.native_trash')='object'`, string(undoTrash), entry.id); err != nil {
		return err
	}
	return tx.Commit()
}

func persistMutationTrashState(ctx context.Context, database db.Handle, id string, trash *sourceTrashRecovery) error {
	if trash == nil {
		return nil
	}
	dbCtx := context.WithoutCancel(ctx)
	trashJSON, err := json.Marshal(trash)
	if err != nil {
		return err
	}
	tx, err := database.BeginTx(dbCtx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(dbCtx, `UPDATE source_mutations SET plan_json=json_set(plan_json,'$.native_trash',json(?)) WHERE id=? AND json_type(plan_json,'$.native_trash')='object'`, string(trashJSON), id); err != nil {
		return err
	}
	if trash.Reclaimed {
		if _, err := tx.ExecContext(dbCtx, `UPDATE source_history_entries SET undo_plan_json=json_set(undo_plan_json,'$.native_trash',json(?)) WHERE id=? AND json_type(undo_plan_json,'$.native_trash')='object'`, string(trashJSON), id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(dbCtx, `UPDATE source_history_entries SET redo_plan_json=json_set(redo_plan_json,'$.native_trash',json(?)) WHERE id=? AND json_type(redo_plan_json,'$.native_trash')='object'`, string(trashJSON), id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
