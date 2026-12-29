package projectsource

import (
	"context"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/db"
)

// History may point at a later deletion after Redo. It never supplies a journal receipt.
func persistHistoryTrashState(ctx context.Context, database db.Handle, entry *sourceHistoryEntry) error {
	dbCtx := context.WithoutCancel(ctx)
	undoJSON, err := json.Marshal(entry.UndoPlan)
	if err != nil {
		return err
	}
	redoJSON, err := json.Marshal(entry.RedoPlan)
	if err != nil {
		return err
	}
	tx, err := database.BeginTx(dbCtx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(dbCtx, `UPDATE source_history_entries SET undo_plan_json=?, redo_plan_json=? WHERE project_id=? AND id=?`, string(undoJSON), string(redoJSON), entry.ProjectID, entry.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func persistMutationTrashState(ctx context.Context, database db.Handle, slot *retiredSlot) error {
	trash := &slot.trash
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
	if _, err := tx.ExecContext(dbCtx, `UPDATE source_mutations SET plan_json=json_set(plan_json,'$.native_trash',json(?)) WHERE project_id=? AND id=? AND json_type(plan_json,'$.native_trash')='object'`, string(trashJSON), slot.projectID, slot.id); err != nil {
		return err
	}
	if trash.Reclaimed {
		// The project predicate can use the index. CASE also guards the
		// JSON reads from damaged plans outside this project.
		for _, query := range []string{
			`UPDATE source_history_entries SET undo_plan_json=json_set(undo_plan_json,'$.native_trash',json(?))
 WHERE project_id=? AND CASE WHEN project_id=? THEN
 json_extract(undo_plan_json,'$.native_trash.receipt.path')=? AND
 json_extract(undo_plan_json,'$.native_trash.receipt.identity')=? ELSE 0 END`,
			`UPDATE source_history_entries SET redo_plan_json=json_set(redo_plan_json,'$.native_trash',json(?))
 WHERE project_id=? AND CASE WHEN project_id=? THEN
 json_extract(redo_plan_json,'$.native_trash.receipt.path')=? AND
 json_extract(redo_plan_json,'$.native_trash.receipt.identity')=? ELSE 0 END`,
		} {
			if _, err := tx.ExecContext(dbCtx, query, string(trashJSON), slot.projectID, slot.projectID, trash.Receipt.Path, trash.Receipt.Identity); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}
