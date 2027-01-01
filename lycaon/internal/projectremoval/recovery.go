package projectremoval

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/project"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Recover settles abandoned receipts without replaying deletion or extension
// effects, and cleans up after the removals that were cut off. It tells no chat,
// since turns can run beside it. A record that it cannot settle keeps no other
// one from it.
func (o *Owner) Recover(ctx context.Context) error {
	return bootrecovery.EachPage(ctx, "removal", o.Store.unsettled, bootrecovery.Self, func(ctx context.Context, id string) error {
		row, err := o.recoverOperation(ctx, id)
		if err != nil || !row.due() {
			return err
		}
		return o.cleanUp(ctx, row)
	})
}

func (o *Owner) recoverOperation(ctx context.Context, id string) (record, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	row, found, err := o.Store.read(ctx, id)
	if err != nil || !found {
		return record{}, err
	}
	if _, active := o.live(row.ProjectID, id); active {
		return record{}, nil
	}
	return o.replay(ctx, row)
}

// replay answers from a record that no run holds. An interrupted removal gets
// the outcome that the registry shows; what it owes is left to the caller.
func (o *Owner) replay(ctx context.Context, row record) (record, error) {
	if row.Settled {
		if row.Result.ManagedFilesState == wire.ManagedFilesStatePending {
			o.settleManagedFiles(ctx, &row.Result)
			if row.Result.ManagedFilesState != wire.ManagedFilesStatePending {
				return row, o.Store.save(ctx, row)
			}
		}
		return row, nil
	}
	if row.due() {
		return row, nil
	}
	if err := o.observe(ctx, &row.Result); err != nil {
		return row, err
	}
	o.settleManagedFiles(ctx, &row.Result)
	passedPoint := row.Result.Progress != nil && row.Result.Progress.Phase != phasePreparing
	row.Result.Progress = nil
	if row.Result.RootID == "" {
		row.Result.CleanupState = "interrupted"
	}
	row.Result.FailureCode = "removal_interrupted"
	reasons := reasonsFor(row.Result.RootID != "")
	row.Result.Reason = reasons.stoppedRetained
	if removed(row.Result) {
		row.Result.Reason = reasons.stoppedRemoved
	} else if passedPoint {
		row.Result.Reason = reasons.stoppedPartial
	}
	row.conclude()
	return row, o.Store.save(ctx, row)
}

func (s *Store) unsettled(ctx context.Context, after string) ([]string, error) {
	return s.operations(ctx, `SELECT operation_id FROM project_removals WHERE (settled=0 OR json_extract(result_json, '$.managed_files_state')='pending') AND operation_id>? ORDER BY operation_id LIMIT 128`, after)
}

// openFolders lists the unsettled folder removals of a project, or of all.
func (s *Store) openFolders(ctx context.Context, projectID, after string) ([]string, error) {
	return s.operations(ctx, `SELECT operation_id FROM project_removals WHERE settled=0 AND json_extract(result_json, '$.root_id') IS NOT NULL AND (?='' OR project_id=?) AND operation_id>? ORDER BY operation_id LIMIT 128`, projectID, projectID, after)
}

func (s *Store) operations(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.database.QueryContext(ctx, query, args...)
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
