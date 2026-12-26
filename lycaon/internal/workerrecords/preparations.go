package workerrecords

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// StartedFromProject records that a workspace preparation started fresh from
// the project's current source rather than from a saved checkpoint.
const StartedFromProject = "project"

// Preparation references one workspace preparation for a worker.
type Preparation struct {
	SourceResultID    string `json:"source_result_id,omitempty"`
	PreparationRef    string `json:"preparation_ref,omitempty"`
	BindingGeneration int64  `json:"binding_generation"`
	StartedFrom       string `json:"started_from,omitempty"`
	LostRoundJobID    string `json:"lost_round_job_id,omitempty"`
	LostLaneRef       string `json:"lost_lane_ref,omitempty"`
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
	prep.PreparationRef = strings.TrimSpace(prep.PreparationRef)
	prep.StartedFrom = strings.TrimSpace(prep.StartedFrom)
	prep.LostRoundJobID = strings.TrimSpace(prep.LostRoundJobID)
	prep.LostLaneRef = strings.TrimSpace(prep.LostLaneRef)
	if prep.BindingGeneration < 0 {
		return PreparationReceipt{}, ErrInvalidPreparation
	}
	return run(ctx, s, actor, op, "record_preparation", []any{workerID, prep}, func(q *db.Queries, _ *sql.Tx) (PreparationReceipt, error) {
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
		if err := q.InsertWorkerWorkspacePreparation(ctx, db.InsertWorkerWorkspacePreparationParams{
			WorkerID: w.ID, Generation: generation, SourceResultID: nullString(prep.SourceResultID),
			PreparationRef:    prep.PreparationRef,
			BindingGeneration: prep.BindingGeneration,
			StartedFrom:       prep.StartedFrom,
			LostRoundJobID:    prep.LostRoundJobID,
			LostLaneRef:       prep.LostLaneRef,
			OperationID:       op.ID, CreatedAt: s.stamp(),
		}); err != nil {
			return PreparationReceipt{}, err
		}
		return PreparationReceipt{WorkerID: w.ID, Generation: generation}, nil
	})
}

// PreparationRecord is one recorded preparation.
type PreparationRecord struct {
	Generation        int64  `json:"generation"`
	SourceResultID    string `json:"source_result_id,omitempty"`
	PreparationRef    string `json:"preparation_ref,omitempty"`
	BindingGeneration int64  `json:"binding_generation"`
	StartedFrom       string `json:"started_from,omitempty"`
	LostRoundJobID    string `json:"lost_round_job_id,omitempty"`
	LostLaneRef       string `json:"lost_lane_ref,omitempty"`
	CreatedAt         string `json:"created_at"`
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
		PreparationRef: p.PreparationRef, BindingGeneration: p.BindingGeneration,
		StartedFrom: p.StartedFrom, LostRoundJobID: p.LostRoundJobID, LostLaneRef: p.LostLaneRef,
		CreatedAt: p.CreatedAt,
	}, true, nil
}
