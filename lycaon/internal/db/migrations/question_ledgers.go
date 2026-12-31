package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/timelayout"
)

//go:embed question_ledgers.sql
var questionLedgersSQL []byte

// QuestionLedgers adds the durable event log and decision transition log, closes
// what jobs that already ended left open, and records what sessions can still
// read: each open decision, with a durable decision_id, and each scan that ended.
func QuestionLedgers() Part {
	return Part{
		Source: questionLedgersSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, string(questionLedgersSQL)); err != nil {
				return err
			}
			if err := backfillActiveWorkerDecisionsTx(ctx, tx); err != nil {
				return err
			}
			return announceReleasedTx(ctx, tx)
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) {
			return 1 << 20, nil
		},
	}
}

type releasedDecision struct {
	childSessionID  string
	jobID           string
	decisionJSON    string
	createdAt       string
	parentSessionID string
}

// backfillActiveWorkerDecisionsTx records every open decision of the released
// store. It writes the rows itself, in the shape these tables have here, so a
// later change of the ledgers leaves this step as it is.
func backfillActiveWorkerDecisionsTx(ctx context.Context, tx *sql.Tx) error {
	decisions, err := releasedDecisionsTx(ctx, tx)
	if err != nil {
		return err
	}
	for _, decision := range decisions {
		if err := logReleasedDecisionTx(ctx, tx, decision); err != nil {
			return fmt.Errorf("worker_decisions row of job %s in session %s: %w", decision.jobID, decision.childSessionID, err)
		}
	}
	return nil
}

func releasedDecisionsTx(ctx context.Context, tx *sql.Tx) (decisions []releasedDecision, err error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT d.child_session_id, d.job_id, d.decision_json, d.created_at,
		       COALESCE(j.parent_session_id, d.child_session_id)
		FROM worker_decisions d
		JOIN worker_jobs j ON j.id = d.job_id
		WHERE d.decision_json != ''
		ORDER BY d.created_at, d.job_id`)
	if err != nil {
		return nil, fmt.Errorf("scan active worker_decisions for backfill: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var d releasedDecision
		if err := rows.Scan(&d.childSessionID, &d.jobID, &d.decisionJSON, &d.createdAt, &d.parentSessionID); err != nil {
			return nil, fmt.Errorf("read active worker_decision row: %w", err)
		}
		decisions = append(decisions, d)
	}
	return decisions, rows.Err()
}

// logReleasedDecisionTx gives the decision an ID and writes its opening.
func logReleasedDecisionTx(ctx context.Context, tx *sql.Tx, it releasedDecision) error {
	payload := map[string]any{}
	if err := json.Unmarshal([]byte(it.decisionJSON), &payload); err != nil {
		return fmt.Errorf("decision_json cannot be read: %w", err)
	}
	if payload == nil {
		payload = map[string]any{}
	}
	text := func(key string) string {
		value, _ := payload[key].(string)
		return strings.TrimSpace(value)
	}
	decisionID := text("decision_id")
	if decisionID == "" {
		decisionID = uuid.NewString()
		payload["decision_id"] = decisionID
		upgraded, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("encode: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE worker_decisions SET decision_json = ?, id = ? WHERE child_session_id = ?`,
			string(upgraded), decisionID, it.childSessionID,
		); err != nil {
			return fmt.Errorf("store decision_id: %w", err)
		}
	}
	artifactIDs := extractStringSlice(payload["artifact_ids"])
	if single := text("artifact_id"); single != "" {
		artifactIDs = append([]string{single}, artifactIDs...)
	}
	options, err := json.Marshal(extractStringSlice(payload["options"]))
	if err != nil {
		return fmt.Errorf("encode options: %w", err)
	}
	artifacts, err := json.Marshal(artifactIDs)
	if err != nil {
		return fmt.Errorf("encode artifact IDs: %w", err)
	}
	createdAt := time.Now()
	if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(it.createdAt)); err == nil {
		createdAt = parsed
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO worker_decision_log (
			decision_id, transition, parent_session_id, child_session_id, job_id,
			question, options_json, blocker_class, artifact_ids_json, created_at
		) VALUES (?, 'opened', ?, ?, ?, ?, ?, ?, ?, ?)`,
		decisionID, it.parentSessionID, it.childSessionID, it.jobID,
		text("question"), string(options), text("blocker_class"), string(artifacts), timelayout.Format(createdAt),
	)
	return err
}

// announceReleasedTx writes the event of every logged decision, for the parent
// and the worker, and of every ended scan, for the sessions bound to it, in the
// order they happened. Written here, the end of an old scan is not announced as
// new when the scan's row is written again. A reader's own numbering exists for
// each set of permissions.
func announceReleasedTx(ctx context.Context, tx *sql.Tx) error {
	epoch, now := uuid.NewString(), timelayout.Format(time.Now())
	for _, step := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO event_log_state (singleton, epoch, updated_at)
			SELECT 1, ?, ?
			WHERE EXISTS (SELECT 1 FROM worker_decision_log)
			   OR EXISTS (SELECT 1 FROM session_scan_bindings b JOIN code_scans s ON s.id = b.scan_id WHERE s.completed_at IS NOT NULL)`, []any{epoch, now}},
		{`INSERT INTO event_log (epoch, kind, task_id, requirement_id, round, source_record_id, task_outcome, requirement_state, created_at)
			SELECT ?, 'decision_opened', d.job_id, d.decision_id,
			       COALESCE((SELECT r.ordinal FROM worker_rounds r WHERE r.job_id = d.job_id LIMIT 1), 0),
			       d.decision_id, NULL, 'open', d.created_at AS happened_at
			FROM worker_decision_log d
			UNION ALL
			SELECT ?, 'scan_finished', s.id, NULL, 0, s.id,
			       CASE s.status WHEN 'complete' THEN 'succeeded' WHEN 'canceled' THEN 'canceled'
			                     WHEN 'superseded' THEN 'superseded' ELSE 'failed' END,
			       NULL, s.completed_at
			FROM code_scans s
			WHERE s.completed_at IS NOT NULL AND EXISTS (SELECT 1 FROM session_scan_bindings b WHERE b.scan_id = s.id)
			ORDER BY happened_at, 6`, []any{epoch, epoch}},
		{`INSERT INTO event_log_audience (global_seq, session_id)
			SELECT e.global_seq, d.parent_session_id FROM event_log e JOIN worker_decision_log d ON d.decision_id = e.requirement_id
			UNION
			SELECT e.global_seq, d.child_session_id FROM event_log e JOIN worker_decision_log d ON d.decision_id = e.requirement_id
			UNION
			SELECT e.global_seq, b.session_id FROM event_log e JOIN session_scan_bindings b ON b.scan_id = e.task_id
			WHERE e.kind = 'scan_finished'`, nil},
		{`INSERT INTO event_log_visibility_epochs (session_id, ledger_epoch, basis_key, visible_epoch)
			SELECT a.session_id, ?, b.value, lower(hex(randomblob(16)))
			FROM (SELECT DISTINCT session_id FROM event_log_audience) a,
			     json_each('["coordination","coordination,session","session"]') b`, []any{epoch}},
		{`INSERT INTO event_log_visible_seq (visible_epoch, seq, global_seq)
			SELECT v.visible_epoch, row_number() OVER (PARTITION BY v.visible_epoch ORDER BY a.global_seq), a.global_seq
			FROM event_log_visibility_epochs v
			JOIN event_log_audience a ON a.session_id = v.session_id
			JOIN event_log e ON e.global_seq = a.global_seq
			WHERE v.basis_key = 'coordination,session'
			   OR v.basis_key = CASE e.kind WHEN 'scan_finished' THEN 'session' ELSE 'coordination' END`, nil},
		{`UPDATE event_log_visibility_epochs SET next_seq =
			1 + (SELECT count(*) FROM event_log_visible_seq s WHERE s.visible_epoch = event_log_visibility_epochs.visible_epoch)`, nil},
		{`INSERT INTO task_event_watermarks (task_id, task_kind, session_id, ledger_epoch, started_global_seq, settled_global_seq)
			SELECT e.task_id, 'scan', a.session_id, e.epoch, 0, e.global_seq
			FROM event_log e JOIN event_log_audience a ON a.global_seq = e.global_seq
			WHERE e.kind = 'scan_finished'`, nil},
		{`INSERT INTO task_visible_watermarks (task_id, session_id, visible_epoch, started_seq, settled_seq)
			SELECT w.task_id, w.session_id, v.visible_epoch, 0,
			       (SELECT count(*) FROM event_log_visible_seq s
			        WHERE s.visible_epoch = v.visible_epoch AND s.global_seq <= w.settled_global_seq)
			FROM task_event_watermarks w JOIN event_log_visibility_epochs v ON v.session_id = w.session_id`, nil},
	} {
		if _, err := tx.ExecContext(ctx, step.sql, step.args...); err != nil {
			return fmt.Errorf("announce open decisions and ended scans: %w", err)
		}
	}
	return nil
}

func extractStringSlice(raw any) []string {
	arr, ok := raw.([]any)
	if !ok {
		return []string{}
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
