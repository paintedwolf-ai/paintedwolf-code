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
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// SQL persists decisions in the main database.
type SQL struct {
	db      db.Handle
	queries *db.Queries
	changed func(ctx context.Context, childSessionID string)
}

// NewSQL returns a durable decision store.
func NewSQL(database db.Handle) *SQL {
	if database == nil {
		return &SQL{}
	}
	return &SQL{db: database, queries: db.New(database)}
}

// SetOnChanged attaches a post-commit observer of a worker's stored decision.
func (s *SQL) SetOnChanged(changed func(ctx context.Context, childSessionID string)) {
	if s != nil {
		s.changed = changed
	}
}

// Put stores the decision and owes it to the worker's coordinator in one
// transaction, so whoever learns of the decision finds it owed. Putting the
// stored decision again changes neither.
func (s *SQL) Put(ctx context.Context, decision api.WorkerDecisionRequest) (api.WorkerDecisionRequest, error) {
	if s == nil || s.queries == nil || s.db == nil {
		return api.WorkerDecisionRequest{}, fmt.Errorf("decision store not configured")
	}
	decision, err := normalizeDecision(decision)
	if err != nil {
		return api.WorkerDecisionRequest{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return api.WorkerDecisionRequest{}, err
	}
	defer func() { _ = tx.Rollback() }()
	stored, _, err := s.putTx(ctx, tx, decision)
	if err != nil {
		return api.WorkerDecisionRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return api.WorkerDecisionRequest{}, err
	}
	if s.changed != nil {
		s.changed(ctx, stored.ChildSessionID)
	}
	return stored, nil
}

// errRoundEnded refuses a decision of a round that no longer runs.
var errRoundEnded = errors.New("the decision's round has ended")

// decisionRound is the running round that a decision belongs to.
type decisionRound struct {
	parentSessionID string
	ordinal         int64
}

// askingRound verifies that the decision's job is the running round of its chat.
func askingRound(ctx context.Context, tx *sql.Tx, decision api.WorkerDecisionRequest) (decisionRound, error) {
	// Verify authoritative job, child ownership, and actual worker round inside tx.
	// Missing or mismatched round associations are rejected rather than coalesced to 0.
	var parentSessionID, jobChildSessionID, workerChildSessionID string
	var round int64
	var status api.WorkerStatus
	var settled bool
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(j.parent_session_id, ''),
		       COALESCE(j.child_session_id, ''),
		       COALESCE(w.child_session_id, ''),
		       r.ordinal, j.status, r.settled_at IS NOT NULL
		FROM worker_jobs j
		JOIN worker_rounds r ON r.job_id = j.id
		JOIN workers w ON w.id = r.worker_id
		WHERE j.id = ?`,
		decision.WorkerID,
	).Scan(&parentSessionID, &jobChildSessionID, &workerChildSessionID, &round, &status, &settled)
	if errors.Is(err, sql.ErrNoRows) {
		return decisionRound{}, fmt.Errorf("decision job %s missing authoritative worker round binding", decision.WorkerID)
	}
	if err != nil {
		return decisionRound{}, fmt.Errorf("verify decision job %s: %w", decision.WorkerID, err)
	}
	if status.IsTerminal() || settled {
		return decisionRound{}, fmt.Errorf("decision job %s: %w", decision.WorkerID, errRoundEnded)
	}
	if round <= 0 {
		return decisionRound{}, fmt.Errorf("decision job %s has invalid round %d", decision.WorkerID, round)
	}
	if strings.TrimSpace(jobChildSessionID) != decision.ChildSessionID {
		return decisionRound{}, fmt.Errorf("decision job %s does not belong to child session %s", decision.WorkerID, decision.ChildSessionID)
	}
	if strings.TrimSpace(workerChildSessionID) != "" && strings.TrimSpace(workerChildSessionID) != decision.ChildSessionID {
		return decisionRound{}, fmt.Errorf("decision worker does not match child session %s", decision.ChildSessionID)
	}
	ledgerParentID := strings.TrimSpace(parentSessionID)
	if ledgerParentID == "" {
		ledgerParentID = decision.ChildSessionID
	}
	return decisionRound{parentSessionID: ledgerParentID, ordinal: round}, nil
}

// putTx stores the decision and owes it, and reports whether it was new. The
// decision's ID is minted when it has none.
func (s *SQL) putTx(ctx context.Context, tx *sql.Tx, decision api.WorkerDecisionRequest) (api.WorkerDecisionRequest, bool, error) {
	round, err := askingRound(ctx, tx, decision)
	if err != nil {
		return api.WorkerDecisionRequest{}, false, err
	}
	now := time.Now().UTC()
	q := s.queries.WithTx(tx)
	var retryOf string
	existingRow, getErr := q.GetWorkerDecision(ctx, decision.ChildSessionID)
	switch {
	case getErr == nil:
		existing, _, decErr := decodeStoredDecision(existingRow.ChildSessionID, existingRow.JobID, existingRow.DecisionJson)
		if decErr != nil {
			return api.WorkerDecisionRequest{}, false, decErr
		}
		if sameDecisionRequest(existing, decision) {
			return existing, false, nil
		}
		// Replacing an active decision clears the superseded decision first.
		if err := questionledgers.RecordDecisionTransitionTx(ctx, tx, existing.DecisionID, questionledgers.DecisionCleared, now); err != nil {
			return api.WorkerDecisionRequest{}, false, err
		}
		if err := owedresults.WithdrawQuestionTx(ctx, tx, existing.WorkerID); err != nil {
			return api.WorkerDecisionRequest{}, false, err
		}
		if existing.WorkerID == decision.WorkerID {
			retryOf = existing.DecisionID
		}
	case !db.IsNoRows(getErr):
		return api.WorkerDecisionRequest{}, false, getErr
	}

	if decision.DecisionID == "" || decision.DecisionID == retryOf {
		decision.DecisionID = uuid.NewString()
	}
	raw, err := json.Marshal(decision)
	if err != nil {
		return api.WorkerDecisionRequest{}, false, fmt.Errorf("encode decision: %w", err)
	}
	if err := q.UpsertWorkerDecision(ctx, db.UpsertWorkerDecisionParams{
		ChildSessionID: decision.ChildSessionID, JobID: decision.WorkerID,
		DecisionJson: string(raw), CreatedAt: timelayout.Format(now),
		ID: decision.DecisionID,
	}); err != nil {
		return api.WorkerDecisionRequest{}, false, err
	}

	artifactIDs := append([]string(nil), decision.ArtifactIDs...)
	if decision.ArtifactID != "" {
		artifactIDs = append([]string{decision.ArtifactID}, artifactIDs...)
	}
	if _, err := questionledgers.RecordDecisionOpenedTx(ctx, tx, questionledgers.DecisionOpenInput{
		DecisionID:      decision.DecisionID,
		ParentSessionID: round.parentSessionID,
		ChildSessionID:  decision.ChildSessionID,
		JobID:           decision.WorkerID,
		Round:           round.ordinal,
		Question:        decision.Question,
		Options:         decision.Options,
		BlockerClass:    string(decision.BlockerClass),
		ArtifactIDs:     artifactIDs,
		RetryOf:         retryOf,
		CreatedAt:       now,
	}); err != nil {
		return api.WorkerDecisionRequest{}, false, err
	}
	if err := owedresults.OpenQuestionTx(ctx, tx, decision.WorkerID, now); err != nil {
		return api.WorkerDecisionRequest{}, false, err
	}

	return decision, true, nil
}

func sameDecisionRequest(existing, incoming api.WorkerDecisionRequest) bool {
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

func decodeStoredDecision(childSessionID, jobID, raw string) (api.WorkerDecisionRequest, bool, error) {
	var decision api.WorkerDecisionRequest
	if err := json.Unmarshal([]byte(raw), &decision); err != nil {
		return api.WorkerDecisionRequest{}, false, fmt.Errorf("decode decision: %w", err)
	}
	if strings.TrimSpace(decision.DecisionID) == "" {
		return api.WorkerDecisionRequest{}, false, fmt.Errorf("decision for job %s missing decision_id", jobID)
	}
	if strings.TrimSpace(decision.WorkerID) != strings.TrimSpace(jobID) {
		return api.WorkerDecisionRequest{}, false, fmt.Errorf("decision job identity mismatch")
	}
	if strings.TrimSpace(decision.ChildSessionID) != strings.TrimSpace(childSessionID) {
		return api.WorkerDecisionRequest{}, false, fmt.Errorf("decision child identity mismatch")
	}
	return decision, true, nil
}
