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

	// Verify authoritative job, child ownership, and actual worker round inside tx.
	// Missing or mismatched round associations are rejected rather than coalesced to 0.
	var parentSessionID, jobChildSessionID, workerChildSessionID string
	var round int64
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(j.parent_session_id, ''),
		       COALESCE(j.child_session_id, ''),
		       COALESCE(w.child_session_id, ''),
		       r.ordinal
		FROM worker_jobs j
		JOIN worker_rounds r ON r.job_id = j.id
		JOIN workers w ON w.id = r.worker_id
		WHERE j.id = ?`,
		decision.WorkerID,
	).Scan(&parentSessionID, &jobChildSessionID, &workerChildSessionID, &round)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("decision job %s missing authoritative worker round binding", decision.WorkerID)
	}
	if err != nil {
		return fmt.Errorf("verify decision job %s: %w", decision.WorkerID, err)
	}
	if round <= 0 {
		return fmt.Errorf("decision job %s has invalid round %d", decision.WorkerID, round)
	}
	if strings.TrimSpace(jobChildSessionID) != decision.ChildSessionID {
		return fmt.Errorf("decision job %s does not belong to child session %s", decision.WorkerID, decision.ChildSessionID)
	}
	if strings.TrimSpace(workerChildSessionID) != "" && strings.TrimSpace(workerChildSessionID) != decision.ChildSessionID {
		return fmt.Errorf("decision worker does not match child session %s", decision.ChildSessionID)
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
			if err := tx.Commit(); err != nil {
				return err
			}
			if s.onPut != nil {
				s.onPut(ctx, existing)
			}
			return nil
		}
		// Replacing an active decision clears the superseded decision first.
		if strings.TrimSpace(existing.DecisionID) == "" {
			return fmt.Errorf("active decision for child %s missing decision_id", decision.ChildSessionID)
		}
		if err := questionledgers.RecordDecisionTransitionTx(ctx, tx, existing.DecisionID, questionledgers.DecisionCleared, "", now); err != nil {
			return err
		}
		if existing.WorkerID == decision.WorkerID {
			retryOf = existing.DecisionID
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

// ClearDecision clears the active decision for childSessionID only if its
// decision_id matches expectedDecisionID inside the transaction (CAS). A
// delayed clear of a superseded decision returns (false, nil) and leaves the
// current replacement open. Corrupt active data fails with an error.
func (s *SQL) ClearDecision(ctx context.Context, childSessionID, expectedDecisionID string) (bool, error) {
	if s == nil || s.queries == nil || s.db == nil {
		return false, fmt.Errorf("decision store not configured")
	}
	childID := strings.TrimSpace(childSessionID)
	expectedID := strings.TrimSpace(expectedDecisionID)
	if childID == "" || expectedID == "" {
		return false, fmt.Errorf("decision clear requires child_session_id and expected decision_id")
	}

	now := time.Now().UTC()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	q := s.queries.WithTx(tx)
	row, getErr := q.GetWorkerDecision(ctx, childID)
	if db.IsNoRows(getErr) {
		return false, nil
	}
	if getErr != nil {
		return false, getErr
	}
	active, _, decErr := decodeStoredDecision(row.ChildSessionID, row.JobID, row.DecisionJson)
	if decErr != nil {
		return false, decErr
	}
	if strings.TrimSpace(active.DecisionID) == "" {
		return false, fmt.Errorf("active decision for child %s missing decision_id", childID)
	}
	if strings.TrimSpace(active.DecisionID) != expectedID {
		// Delayed clear for a different/superseded request: leave active open.
		return false, nil
	}

	if err := q.DeleteWorkerDecision(ctx, childID); err != nil {
		return false, err
	}
	if err := questionledgers.RecordDecisionTransitionTx(ctx, tx, expectedID, questionledgers.DecisionCleared, "", now); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if s.onClear != nil {
		s.onClear(ctx, childID)
	}
	return true, nil
}

// Clear performs deliberate child-session teardown, clearing any active
// decision for childSessionID. Corrupt active data fails with an error rather
// than being silently discarded. For request-specific cancellation, use
// ClearDecision with the expected decision_id.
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
	switch {
	case getErr == nil:
		dec, _, decErr := decodeStoredDecision(row.ChildSessionID, row.JobID, row.DecisionJson)
		if decErr != nil {
			return decErr
		}
		activeDecisionID = strings.TrimSpace(dec.DecisionID)
	case !db.IsNoRows(getErr):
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
