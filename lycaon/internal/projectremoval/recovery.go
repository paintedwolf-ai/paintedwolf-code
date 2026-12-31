package projectremoval

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Recover settles abandoned receipts without replaying deletion or extension effects.
func (o *Owner) Recover(ctx context.Context) error {
	after := ""
	var errs []error
	for {
		ids, err := o.Store.unsettled(ctx, after)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if len(ids) == 0 {
			return errors.Join(errs...)
		}
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return errors.Join(append(errs, err)...)
			}
			if err := o.recoverOperation(ctx, id); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return errors.Join(append(errs, err)...)
				}
				errs = append(errs, err)
			}
		}
		after = ids[len(ids)-1]
	}
}

func (o *Owner) recoverOperation(ctx context.Context, id string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	row, found, err := o.Store.read(ctx, id)
	if err != nil || !found {
		return err
	}
	if _, active := o.live(row.ProjectID, id); active {
		return nil
	}
	_, err = o.replay(ctx, row)
	return err
}

func (o *Owner) replay(ctx context.Context, row record) (wire.ProjectRemovalResult, error) {
	if row.Settled {
		if row.Result.ManagedFilesState == wire.ManagedFilesStatePending {
			o.settleManagedFiles(ctx, &row.Result)
			if row.Result.ManagedFilesState != wire.ManagedFilesStatePending {
				return row.Result, o.Store.save(ctx, row.Result, true)
			}
		}
		return row.Result, nil
	}
	_, err := project.GetForRemoval(ctx, o.Projects, row.ProjectID)
	switch {
	case errors.Is(err, project.ErrNotFound):
		row.Result.ProjectState = "deleted"
	case err != nil:
		return row.Result, err
	default:
		row.Result.ProjectState = "retained"
	}
	passedPoint := passedPointOfNoReturn(row.Result)
	o.settleManagedFiles(ctx, &row.Result)
	row.Result.Progress = nil
	row.Result.CleanupState = "interrupted"
	row.Result.FailureCode = "removal_interrupted"
	if passedPoint && row.Result.ProjectState == "retained" {
		row.Result.Reason = PartialDeletionInterruptedReason
	} else {
		row.Result.Reason = "Removal was interrupted. Review the project and extension settings before starting another operation."
	}
	return row.Result, o.Store.save(ctx, row.Result, true)
}

func passedPointOfNoReturn(result wire.ProjectRemovalResult) bool {
	return result.Progress != nil && result.Progress.Phase != "" && result.Progress.Phase != "preparing"
}

func (s *Store) unsettled(ctx context.Context, after string) ([]string, error) {
	rows, err := s.database.QueryContext(ctx, `SELECT operation_id FROM project_removals WHERE (settled=0 OR json_extract(result_json, '$.managed_files_state')='pending') AND operation_id>? ORDER BY operation_id LIMIT 128`, after)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (o *Owner) settleManagedFiles(ctx context.Context, result *wire.ProjectRemovalResult) {
	if o.Managed == nil || result.ManagedFilesState != wire.ManagedFilesStatePending {
		return
	}
	_, err := project.GetForRemoval(ctx, o.Projects, result.ProjectID)
	projectDeleted := errors.Is(err, project.ErrNotFound)
	if err != nil && !projectDeleted {
		return
	}
	state, err := o.Managed.Remove(ctx, result.ProjectID, result.OperationID, projectDeleted)
	if err != nil {
		slog.WarnContext(ctx, "managed project files await cleanup", "operation_id", result.OperationID, "error", err)
		return
	}
	result.ManagedFilesState = state
}
