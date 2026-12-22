package decisions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// SQL persists decisions in the main database.
type SQL struct {
	db      db.Handle
	queries *db.Queries
	onPut   func(ctx context.Context, decision api.WorkerDecisionRequest)
	onClear func(ctx context.Context, childSessionID string)
}

// NewSQL returns a durable decision store.
func NewSQL(database db.Handle) *SQL {
	if database == nil {
		return &SQL{}
	}
	return &SQL{db: database, queries: db.New(database)}
}

// SetWatchHooks attaches post-commit observers for decision creation and clearance.
func (s *SQL) SetWatchHooks(onPut func(ctx context.Context, decision api.WorkerDecisionRequest), onClear func(ctx context.Context, childSessionID string)) {
	if s == nil {
		return
	}
	s.onPut = onPut
	s.onClear = onClear
}

func (s *SQL) Put(ctx context.Context, decision api.WorkerDecisionRequest) error {
	if s == nil || s.queries == nil || s.db == nil {
		return fmt.Errorf("decision store not configured")
	}
	decision, err := normalizeDecision(decision)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Verify authoritative job, child ownership, and round inside tx.
	var parentSessionID, jobChildSessionID string
	var round int64
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(j.parent_session_id, ''),
		       COALESCE(j.child_session_id, ''),
		       COALESCE((SELECT r.ordinal FROM worker_rounds r WHERE r.job_id = j.id LIMIT 1), 0)
		FROM worker_jobs j WHERE j.id = ?`,
		decision.WorkerID,
	).Scan(&parentSessionID, &jobChildSessionID, &round)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("decision job %s not found", decision.WorkerID)
	}
	if err != nil {
		return fmt.Errorf("verify decision job %s: %w", decision.WorkerID, err)
	}
	if strings.TrimSpace(jobChildSessionID) != decision.ChildSessionID {
		return fmt.Errorf("decision job %s does not belong to child session %s", decision.WorkerID, decision.ChildSessionID)
	}
	ledgerParentID := strings.TrimSpace(parentSessionID)
	if ledgerParentID == "" {
		ledgerParentID = decision.ChildSessionID
	}

	q := s.queries.WithTx(tx)
	var retryOf string
	existingRow, getErr := q.GetWorkerDecision(ctx, decision.ChildSessionID)
	switch {
	case getErr == nil:
		existing, _, decErr := decodeStoredDecision(existingRow.ChildSessionID, existingRow.JobID, existingRow.DecisionJson)
		if decErr != nil {
			return decErr
		}
		if sameDecisionRequest(existing, decision) {
			// Idempotent retry: keep the already-assigned decision_id without
			// writing a duplicate opened transition.
			if err := tx.Commit(); err != nil {
				return err
			}
			if s.onPut != nil {
				s.onPut(ctx, existing)
			}
			return nil
		}
		// Replacing an active decision clears the superseded decision first.
		if strings.TrimSpace(existing.DecisionID) != "" {
			if err := questionledgers.RecordDecisionTransitionTx(ctx, tx, existing.DecisionID, questionledgers.DecisionCleared, "", now); err != nil {
				return err
			}
			if existing.WorkerID == decision.WorkerID {
				retryOf = existing.DecisionID
			}
		}
	case !db.IsNoRows(getErr):
		return getErr
	}

	if strings.TrimSpace(decision.DecisionID) == "" {
		decision.DecisionID = uuid.NewString()
	}
	raw, err := json.Marshal(decision)
	if err != nil {
		return fmt.Errorf("encode decision: %w", err)
	}
	if err := q.UpsertWorkerDecision(ctx, db.UpsertWorkerDecisionParams{
		ChildSessionID: decision.ChildSessionID, JobID: decision.WorkerID,
		DecisionJson: string(raw), CreatedAt: timelayout.Format(now),
	}); err != nil {
		return err
	}

	artifactIDs := append([]string(nil), decision.ArtifactIDs...)
	if decision.ArtifactID != "" {
		artifactIDs = append([]string{decision.ArtifactID}, artifactIDs...)
	}
	if _, err := questionledgers.RecordDecisionOpenedTx(ctx, tx, questionledgers.DecisionOpenInput{
		DecisionID:      decision.DecisionID,
		ParentSessionID: ledgerParentID,
		ChildSessionID:  decision.ChildSessionID,
		JobID:           decision.WorkerID,
		Round:           round,
		Question:        decision.Question,
		Options:         decision.Options,
		BlockerClass:    string(decision.BlockerClass),
		ArtifactIDs:     artifactIDs,
		RetryOf:         retryOf,
		CreatedAt:       now,
	}); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	if s.onPut != nil {
		s.onPut(ctx, decision)
	}
	return nil
}

func sameDecisionRequest(existing, incoming api.WorkerDecisionRequest) bool {
	if incoming.DecisionID != "" && existing.DecisionID != incoming.DecisionID {
		return false
	}
	a, errA := normalizeDecision(existing)
	b, errB := normalizeDecision(incoming)
	if errA != nil || errB != nil {
		return false
	}
	a.DecisionID, b.DecisionID = "", ""
	return reflect.DeepEqual(a, b)
}

func (s *SQL) Get(ctx context.Context, childSessionID string) (api.WorkerDecisionRequest, bool, error) {
	if s == nil || s.queries == nil {
		return api.WorkerDecisionRequest{}, false, fmt.Errorf("decision store not configured")
	}
	row, err := s.queries.GetWorkerDecision(ctx, strings.TrimSpace(childSessionID))
	if db.IsNoRows(err) {
		return api.WorkerDecisionRequest{}, false, nil
	}
	if err != nil {
		return api.WorkerDecisionRequest{}, false, err
	}
	return decodeStoredDecision(row.ChildSessionID, row.JobID, row.DecisionJson)
}

func (s *SQL) GetByJob(ctx context.Context, jobID string) (api.WorkerDecisionRequest, bool, error) {
	if s == nil || s.queries == nil {
		return api.WorkerDecisionRequest{}, false, fmt.Errorf("decision store not configured")
	}
	row, err := s.queries.GetWorkerDecisionByJob(ctx, strings.TrimSpace(jobID))
	if db.IsNoRows(err) {
		return api.WorkerDecisionRequest{}, false, nil
	}
	if err != nil {
		return api.WorkerDecisionRequest{}, false, err
	}
	return decodeStoredDecision(row.ChildSessionID, row.JobID, row.DecisionJson)
}

func (s *SQL) Clear(ctx context.Context, childSessionID string) error {
	if s == nil || s.queries == nil || s.db == nil {
		return fmt.Errorf("decision store not configured")
	}
	childID := strings.TrimSpace(childSessionID)
	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	q := s.queries.WithTx(tx)
	var activeDecisionID string
	row, getErr := q.GetWorkerDecision(ctx, childID)
	if getErr == nil {
		if dec, _, decErr := decodeStoredDecision(row.ChildSessionID, row.JobID, row.DecisionJson); decErr == nil {
			activeDecisionID = strings.TrimSpace(dec.DecisionID)
		}
	} else if !db.IsNoRows(getErr) {
		return getErr
	}

	if err := q.DeleteWorkerDecision(ctx, childID); err != nil {
		return err
	}
	if activeDecisionID != "" {
		if err := questionledgers.RecordDecisionTransitionTx(ctx, tx, activeDecisionID, questionledgers.DecisionCleared, "", now); err != nil {
			return err
		}
	}
	if err := questionledgers.ClearOpenDecisionsForChildTx(ctx, tx, childID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if s.onClear != nil {
		s.onClear(ctx, childID)
	}
	return nil
}

func decodeStoredDecision(childSessionID, jobID, raw string) (api.WorkerDecisionRequest, bool, error) {
	var decision api.WorkerDecisionRequest
	if err := json.Unmarshal([]byte(raw), &decision); err != nil {
		return api.WorkerDecisionRequest{}, false, fmt.Errorf("decode decision: %w", err)
	}
	if strings.TrimSpace(decision.WorkerID) != strings.TrimSpace(jobID) {
		return api.WorkerDecisionRequest{}, false, fmt.Errorf("decision job identity mismatch")
	}
	if strings.TrimSpace(decision.ChildSessionID) != strings.TrimSpace(childSessionID) {
		return api.WorkerDecisionRequest{}, false, fmt.Errorf("decision child identity mismatch")
	}
	return decision, true, nil
}
