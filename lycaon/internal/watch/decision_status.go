package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/watchkind"
)

// openDecisionsSQL lists the decisions a coordinator's workers wait on now.
const openDecisionsSQL = `SELECT d.job_id, COALESCE(w.name, ''), d.created_at, d.child_session_id, d.decision_json
	FROM worker_decisions d
	JOIN worker_jobs j ON j.id = d.job_id
	LEFT JOIN worker_rounds r ON r.job_id = d.job_id
	LEFT JOIN workers w ON w.id = r.worker_id
	WHERE j.parent_session_id = ? ORDER BY d.created_at, d.job_id`

// decisionRef names one stored decision.
type decisionRef struct{ childSessionID, occurrenceID string }

// decisionMatch is the match of an open decision. It is recorded only while
// that decision is still stored.
func decisionMatch(kind string, decision OpenWorkerDecisionFact) MatchInput {
	occurrence := decision.occurrenceID()
	return MatchInput{
		SourceKind:   kind,
		OccurrenceID: occurrence,
		Outcome:      awaitstore.OutcomeNeedsDecision,
		Evidence: map[string]any{
			"kind":            kind,
			"worker":          nonEmptyHandle(decision.WorkerHandle, decision.JobID),
			"job_id":          decision.JobID,
			"question":        decision.Request.Question,
			"options":         decision.Request.Options,
			"blocker_class":   string(decision.Request.BlockerClass),
			"decision_status": decisionStatusOpen,
		},
		decision: &decisionRef{childSessionID: strings.TrimSpace(decision.Request.ChildSessionID), occurrenceID: occurrence},
	}
}

// decisionStandsTx reports whether the decision a match is about still waits
// for its answer. Any other match stands.
func decisionStandsTx(ctx context.Context, tx *sql.Tx, input MatchInput) (bool, error) {
	if input.decision == nil {
		return true, nil
	}
	var stored OpenWorkerDecisionFact
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT job_id, created_at, decision_json FROM worker_decisions WHERE child_session_id = ?`,
		input.decision.childSessionID).Scan(&stored.JobID, &stored.AskedAt, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal([]byte(raw), &stored.Request); err != nil {
		return false, fmt.Errorf("decode decision: %w", err)
	}
	return stored.occurrenceID() == input.decision.occurrenceID, nil
}

type damagedDecision struct {
	OpenWorkerDecisionFact
	cause error
}

// storedDecisions reads the decisions a coordinator's workers wait on now. One
// that does not decode still has its worker waiting, so it is told apart.
func storedDecisions(ctx context.Context, q db.DBTX, parentSessionID string) (open []OpenWorkerDecisionFact, damaged []damagedDecision, err error) {
	rows, err := q.QueryContext(ctx, openDecisionsSQL, parentSessionID)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var fact OpenWorkerDecisionFact
		var childSessionID, raw string
		if err := rows.Scan(&fact.JobID, &fact.WorkerHandle, &fact.AskedAt, &childSessionID, &raw); err != nil {
			return nil, nil, err
		}
		if err := json.Unmarshal([]byte(raw), &fact.Request); err != nil {
			damaged = append(damaged, damagedDecision{OpenWorkerDecisionFact: fact, cause: err})
			continue
		}
		fact.Request.ChildSessionID = childSessionID
		open = append(open, fact)
	}
	return open, damaged, rows.Err()
}

// OpenDecisions reads the decisions a coordinator's workers wait on now. One
// that does not decode keeps nothing from the others.
func OpenDecisions(ctx context.Context, q db.DBTX, parentSessionID string) ([]OpenWorkerDecisionFact, error) {
	open, _, err := storedDecisions(ctx, q, parentSessionID)
	return open, err
}

// RecordWorkerDecisions brings the watches of a worker's coordinator in line
// with the decisions its workers wait on now. It neither answers nor clears one.
func (s *Store) RecordWorkerDecisions(ctx context.Context, childSessionID string) error {
	if !s.Configured() {
		return nil
	}
	var parentID string
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(parent_session_id, '') FROM worker_jobs
		WHERE child_session_id = ? ORDER BY created_at DESC LIMIT 1`, strings.TrimSpace(childSessionID)).Scan(&parentID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && parentID == "" {
		return nil
	}
	if err != nil {
		return err
	}
	regs, err := liveSessionWatches(s, ctx, parentID)
	if err != nil {
		return err
	}
	open, err := OpenDecisions(ctx, s.db, parentID)
	if err != nil {
		return err
	}
	var failed []error
	for _, reg := range regs {
		failed = append(failed, recordOpenDecisions(ctx, s, reg, open))
	}
	return errors.Join(append(failed, closeAnsweredDecisions(ctx, s, parentID, ""))...)
}

func recordOpenDecisions(ctx context.Context, s *Store, reg Registration, open []OpenWorkerDecisionFact) error {
	for _, cond := range reg.Conditions {
		if !watchkind.Is(cond.Kind, watchkind.MatchesWorkerDecision) {
			continue
		}
		for _, decision := range open {
			if !workerHandleSelected(cond.Handles, decision.WorkerHandle, decision.JobID) {
				continue
			}
			status := decisionStatusCursorKey(nonEmptyHandle(decision.WorkerHandle, decision.JobID))
			if _, _, err := recordObservation(ctx, s, reg.WatchID, decisionMatch(cond.Kind, decision),
				map[string]string{status: decisionStatusOpen}, &PresentationDecision{}); err != nil {
				return err
			}
		}
	}
	return nil
}

// closeAnsweredDecisions ends the open status of every worker that waits on no
// decision any more. A one-shot decision can be terminal but still waiting for
// collection. An empty watchID means all watches of the session.
func closeAnsweredDecisions(ctx context.Context, s *Store, sessionID, watchID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	open, damaged, err := storedDecisions(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	asking := map[string]bool{}
	for _, decision := range damaged {
		asking[nonEmptyHandle(decision.WorkerHandle, decision.JobID)] = true
		s.unreadable.LeaveOut(ctx, [2]string{decision.JobID, decision.AskedAt}, decision.cause, "a worker's question cannot be read and is left out until it is repaired",
			"job_id", decision.JobID, "session_id", sessionID)
	}
	for _, decision := range open {
		asking[nonEmptyHandle(decision.WorkerHandle, decision.JobID)] = true
		s.unreadable.Read([2]string{decision.JobID, decision.AskedAt})
	}
	regs, err := queryRegistrations(ctx, s, tx, `SELECT `+registrationColumns+` FROM watch_registrations
		WHERE session_id=? AND owner_kind='session' AND slot_released=0 AND (?='' OR watch_id=?)`, sessionID, watchID, watchID)
	if err != nil {
		return err
	}
	changed := false
	for _, reg := range regs {
		closed := false
		for handle, status := range extractDecisionStatusMap(reg.Cursors) {
			if status == decisionStatusOpen && !asking[handle] {
				reg.Cursors[decisionStatusCursorKey(handle)] = decisionStatusClosed
				closed = true
			}
		}
		if !closed {
			continue
		}
		changed = true
		raw, err := json.Marshal(reg.Cursors)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations SET cursors_json=?,updated_at=?,revision=revision+1 WHERE watch_id=?`,
			string(raw), s.clock.Now().UTC().Format(time.RFC3339Nano), reg.WatchID); err != nil {
			return err
		}
		if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision+1); err != nil {
			return err
		}
	}
	if !changed {
		return nil
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	NotifyEvents(s)
	return nil
}
