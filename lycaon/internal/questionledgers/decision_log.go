package questionledgers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// DecisionOpenInput describes an immutable worker decision request being opened.
type DecisionOpenInput struct {
	DecisionID      string
	ParentSessionID string
	ChildSessionID  string
	JobID           string
	Round           int64
	Question        string
	Options         []string
	BlockerClass    string
	ArtifactIDs     []string
	RetryOf         string
	CreatedAt       time.Time
}

// DecisionRecord is one worker decision as asked, with the furthest transition
// it reached.
type DecisionRecord struct {
	DecisionID      string
	JobID           string
	Question        string
	OptionsJSON     string
	BlockerClass    string
	ArtifactIDsJSON string
	RetryOf         string
	LatestState     DecisionTransition
	// WorkerID, Worker and Round name who asked, and are empty when the round is
	// gone.
	WorkerID, Worker string
	Round            int64
	// AskedAt and AnsweredAt are stored times. AnsweredAt is empty unless the
	// decision was answered.
	AskedAt, AnsweredAt string
}

// RecordDecisionOpenedTx records the immutable opening row in
// worker_decision_log and writes the paired decision_opened event to event_log
// in the same transaction. It returns the assigned decision_id.
func RecordDecisionOpenedTx(ctx context.Context, tx *sql.Tx, in DecisionOpenInput) (string, error) {
	if tx == nil {
		return "", errors.New("questionledgers: transaction required")
	}
	decisionID := strings.TrimSpace(in.DecisionID)
	if decisionID == "" {
		decisionID = uuid.NewString()
	}
	parentID := strings.TrimSpace(in.ParentSessionID)
	childID := strings.TrimSpace(in.ChildSessionID)
	jobID := strings.TrimSpace(in.JobID)
	if parentID == "" || childID == "" || jobID == "" {
		return "", errors.New("questionledgers: decision parent_session_id, child_session_id, and job_id are required")
	}
	optionsRaw, err := json.Marshal(nonNilStrings(in.Options))
	if err != nil {
		return "", fmt.Errorf("encode decision options: %w", err)
	}
	artifactsRaw, err := json.Marshal(nonNilStrings(in.ArtifactIDs))
	if err != nil {
		return "", fmt.Errorf("encode decision artifact_ids: %w", err)
	}
	ts := in.CreatedAt.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	createdAt := timelayout.Format(ts)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO worker_decision_log (
			decision_id, transition, parent_session_id, child_session_id, job_id,
			question, options_json, blocker_class, artifact_ids_json, retry_of,
			created_at
		) VALUES (?, 'opened', ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?)
		ON CONFLICT(decision_id, transition) DO NOTHING`,
		decisionID, parentID, childID, jobID,
		strings.TrimSpace(in.Question), string(optionsRaw),
		strings.TrimSpace(in.BlockerClass), string(artifactsRaw),
		strings.TrimSpace(in.RetryOf), createdAt,
	); err != nil {
		return "", fmt.Errorf("insert worker_decision_log opened: %w", err)
	}

	if err := AppendEventTx(ctx, tx, EventInput{
		Kind:             "decision_opened",
		TaskID:           jobID,
		RequirementID:    decisionID,
		Round:            in.Round,
		SourceRecordID:   decisionID,
		RequirementState: string(ReqOpen),
		CreatedAt:        ts,
	}); err != nil {
		return "", err
	}
	return decisionID, nil
}

// RecordDecisionTransitionTx records how an existing decision ended, answered
// or cleared. A decision ends once: one that has ended keeps its first end.
func RecordDecisionTransitionTx(ctx context.Context, tx *sql.Tx, decisionID string, transition DecisionTransition, at time.Time) error {
	if tx == nil {
		return errors.New("questionledgers: transaction required")
	}
	decisionID = strings.TrimSpace(decisionID)
	if decisionID == "" {
		return errors.New("questionledgers: decision_id required")
	}
	if transition != DecisionAnswered && transition != DecisionCleared {
		return fmt.Errorf("questionledgers: invalid decision transition %q", transition)
	}
	var parentID, childID, jobID string
	err := tx.QueryRowContext(ctx, `
		SELECT parent_session_id, child_session_id, job_id
		FROM worker_decision_log
		WHERE decision_id = ? AND transition = 'opened'`,
		decisionID,
	).Scan(&parentID, &childID, &jobID)
	if err != nil {
		return fmt.Errorf("lookup opened decision %s: %w", decisionID, err)
	}
	ts := at.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO worker_decision_log (
			decision_id, transition, parent_session_id, child_session_id, job_id,
			created_at
		)
		SELECT ?1, ?2, ?3, ?4, ?5, ?6
		WHERE NOT EXISTS (
			SELECT 1 FROM worker_decision_log
			WHERE decision_id = ?1 AND transition != 'opened')`,
		decisionID, string(transition), parentID, childID, jobID,
		timelayout.Format(ts),
	); err != nil {
		return fmt.Errorf("insert worker_decision_log %s: %w", transition, err)
	}
	return nil
}

// ClearDecisionsOfJobTx records that every decision jobID still waits for was
// cleared.
func ClearDecisionsOfJobTx(ctx context.Context, tx *sql.Tx, jobID string, at time.Time) error {
	if tx == nil {
		return errors.New("questionledgers: transaction required")
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO worker_decision_log (
			decision_id, transition, parent_session_id, child_session_id, job_id, created_at
		)
		SELECT o.decision_id, ?, o.parent_session_id, o.child_session_id, o.job_id, ?
		FROM worker_decision_log o
		WHERE o.job_id = ? AND o.transition = 'opened'
		  AND NOT EXISTS (
		      SELECT 1 FROM worker_decision_log d
		      WHERE d.decision_id = o.decision_id AND d.transition != 'opened')`,
		string(DecisionCleared), timelayout.Format(at.UTC()), strings.TrimSpace(jobID))
	if err != nil {
		return fmt.Errorf("clear decisions of job %s: %w", jobID, err)
	}
	return nil
}

// decisionLogSelect reads each opened decision with its furthest transition.
const decisionLogSelect = `
	SELECT o.decision_id, o.job_id,
	       o.question, o.options_json, o.blocker_class, o.artifact_ids_json,
	       COALESCE(o.retry_of, ''), latest.transition,
	       COALESCE(w.id, ''), COALESCE(w.name, ''), COALESCE(r.ordinal, 0), o.created_at,
	       CASE latest.transition WHEN 'answered' THEN latest.created_at ELSE '' END
	FROM worker_decision_log o
	LEFT JOIN worker_rounds r ON r.job_id = o.job_id
	LEFT JOIN workers w ON w.id = r.worker_id
	JOIN worker_decision_log latest ON latest.decision_id = o.decision_id
	 AND latest.transition = COALESCE(
	       (SELECT 'answered' FROM worker_decision_log t WHERE t.decision_id = o.decision_id AND t.transition = 'answered'),
	       (SELECT 'cleared' FROM worker_decision_log t WHERE t.decision_id = o.decision_id AND t.transition = 'cleared'),
	       'opened')
	WHERE o.transition = 'opened'`

// ListDecisionsTx returns decisions visible to sessionID (all parent_session
// decisions for a coordinator, or own child_session decisions for a worker)
// inside the caller's read transaction.
func ListDecisionsTx(ctx context.Context, tx *sql.Tx, sessionID string, isWorker bool, decisionIDFilter string) ([]DecisionRecord, error) {
	if tx == nil {
		return nil, errors.New("questionledgers: transaction required")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, nil
	}
	query := decisionLogSelect + ` AND o.parent_session_id = ?`
	if isWorker {
		query = decisionLogSelect + ` AND o.child_session_id = ?`
	}
	args := []any{sessionID}
	if id := strings.TrimSpace(decisionIDFilter); id != "" {
		query += ` AND o.decision_id = ?`
		args = append(args, id)
	}
	query += ` ORDER BY o.created_at ASC, o.decision_id ASC`

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list worker_decision_log: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []DecisionRecord
	for rows.Next() {
		var r DecisionRecord
		var latest string
		if err := rows.Scan(
			&r.DecisionID, &r.JobID,
			&r.Question, &r.OptionsJSON, &r.BlockerClass, &r.ArtifactIDsJSON,
			&r.RetryOf, &latest,
			&r.WorkerID, &r.Worker, &r.Round, &r.AskedAt, &r.AnsweredAt,
		); err != nil {
			return nil, err
		}
		r.LatestState = DecisionTransition(latest)
		out = append(out, r)
	}
	return out, rows.Err()
}

func nonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}
