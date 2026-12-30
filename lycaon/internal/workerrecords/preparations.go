package workerrecords

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// Preparation references one workspace preparation for a worker.
type Preparation struct {
	SourceResultID    string `json:"source_result_id,omitempty"`
	BaseResultID      string `json:"base_result_id,omitempty"`
	PreparationRef    string `json:"preparation_ref,omitempty"`
	BindingGeneration int64  `json:"binding_generation"`
	// StartLeftOut says that the workspace lacks the result the worker was started on, because a
	// rejection took it out.
	StartLeftOut bool `json:"start_left_out,omitempty"`
}

// PreparationReceipt names a recorded preparation.
type PreparationReceipt struct {
	WorkerID   string `json:"worker_id"`
	Generation int64  `json:"generation"`
}

// RecordPreparation appends the worker's next workspace preparation. Binding
// generations never go backwards.
func (s *Store) RecordPreparation(ctx context.Context, actor Actor, op Op, workerID string, prep Preparation) (PreparationReceipt, error) {
	prep.SourceResultID = strings.TrimSpace(prep.SourceResultID)
	prep.BaseResultID = strings.TrimSpace(prep.BaseResultID)
	prep.PreparationRef = strings.TrimSpace(prep.PreparationRef)
	if prep.BindingGeneration < 0 {
		return PreparationReceipt{}, ErrInvalidPreparation
	}
	return run(ctx, s, actor, op, "record_preparation", []any{workerID, prep}, func(q *db.Queries, tx *sql.Tx) (PreparationReceipt, error) {
		w, err := coordinatorWorker(ctx, q, actor, workerID)
		if err != nil {
			return PreparationReceipt{}, err
		}
		if prep.SourceResultID != "" {
			owner, err := q.GetWorkerResultOwner(ctx, prep.SourceResultID)
			if db.IsNoRows(err) || (err == nil && owner.WorkerID != w.ID) {
				return PreparationReceipt{}, ErrResultNotFound
			}
			if err != nil {
				return PreparationReceipt{}, err
			}
		}
		generation := int64(1)
		latest, err := q.GetLatestWorkerWorkspacePreparation(ctx, w.ID)
		switch {
		case err == nil:
			if prep.BindingGeneration < latest.BindingGeneration {
				return PreparationReceipt{}, ErrInvalidPreparation
			}
			generation = latest.Generation + 1
		case !db.IsNoRows(err):
			return PreparationReceipt{}, err
		}
		startLeftOut := int64(0)
		if prep.StartLeftOut {
			startLeftOut = 1
		}
		if err := q.InsertWorkerWorkspacePreparation(ctx, db.InsertWorkerWorkspacePreparationParams{
			WorkerID: w.ID, Generation: generation, SourceResultID: nullString(prep.SourceResultID),
			BaseResultID:      prep.BaseResultID,
			PreparationRef:    prep.PreparationRef,
			BindingGeneration: prep.BindingGeneration, OperationID: op.ID, CreatedAt: s.stamp(),
			StartLeftOut: startLeftOut,
		}); err != nil {
			return PreparationReceipt{}, err
		}
		if prep.BaseResultID == "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM worker_dependencies WHERE worker_id = ? AND dependency_key = 'base'`, w.ID); err != nil {
				return PreparationReceipt{}, err
			}
		}
		return PreparationReceipt{WorkerID: w.ID, Generation: generation}, nil
	})
}

// PreparationRecord is one recorded preparation.
type PreparationRecord struct {
	Generation        int64  `json:"generation"`
	SourceResultID    string `json:"source_result_id,omitempty"`
	BaseResultID      string `json:"base_result_id,omitempty"`
	PreparationRef    string `json:"preparation_ref,omitempty"`
	BindingGeneration int64  `json:"binding_generation"`
	CreatedAt         string `json:"created_at"`
	StartLeftOut      bool   `json:"start_left_out,omitempty"`
}

// LatestPreparation returns the worker's most recent preparation.
func (s *Store) LatestPreparation(ctx context.Context, actor Actor, workerID string) (PreparationRecord, bool, error) {
	if err := actor.check(); err != nil {
		return PreparationRecord{}, false, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return PreparationRecord{}, false, err
	}
	p, err := s.q.GetLatestWorkerWorkspacePreparation(ctx, w.ID)
	if db.IsNoRows(err) {
		return PreparationRecord{}, false, nil
	}
	if err != nil {
		return PreparationRecord{}, false, err
	}
	return PreparationRecord{
		Generation: p.Generation, SourceResultID: p.SourceResultID.String,
		BaseResultID:   p.BaseResultID,
		PreparationRef: p.PreparationRef, BindingGeneration: p.BindingGeneration, CreatedAt: p.CreatedAt,
		StartLeftOut: p.StartLeftOut != 0,
	}, true, nil
}
