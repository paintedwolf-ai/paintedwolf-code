package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/questionledgers"
)

//go:embed question_ledgers.sql
var questionLedgersSQL []byte

// QuestionLedgers adds the durable event log, decision transition log, and
// transactional presentation arbitration tables, and backfills any active
// pre-upgrade worker_decisions rows with a durable decision_id, opened
// transition, and decision_opened event.
func QuestionLedgers() Part {
	return Part{
		Source: questionLedgersSQL,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, string(questionLedgersSQL)); err != nil {
				return err
			}
			return backfillActiveWorkerDecisionsTx(ctx, tx)
		},
		Writes: func(context.Context, DBTX, uint64) (uint64, error) {
			return 1 << 20, nil
		},
	}
}

func backfillActiveWorkerDecisionsTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT d.child_session_id,
		       d.job_id,
		       d.decision_json,
		       d.created_at,
		       COALESCE(j.parent_session_id, ''),
		       COALESCE((SELECT r.ordinal FROM worker_rounds r WHERE r.job_id = d.job_id LIMIT 1), 0)
		FROM worker_decisions d
		LEFT JOIN worker_jobs j ON j.id = d.job_id`)
	if err != nil {
		return fmt.Errorf("scan active worker_decisions for backfill: %w", err)
	}
	type legacyDecision struct {
		childSessionID  string
		jobID           string
		decisionJSON    string
		createdAt       string
		parentSessionID string
		round           int64
	}
	var items []legacyDecision
	for rows.Next() {
		var it legacyDecision
		if err := rows.Scan(&it.childSessionID, &it.jobID, &it.decisionJSON, &it.createdAt, &it.parentSessionID, &it.round); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read active worker_decision row: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, it := range items {
		var payload map[string]any
		if err := json.Unmarshal([]byte(it.decisionJSON), &payload); err != nil {
			return fmt.Errorf("decode active worker_decision %s: %w", it.childSessionID, err)
		}
		if payload == nil {
			payload = map[string]any{}
		}
		decisionID, _ := payload["decision_id"].(string)
		decisionID = strings.TrimSpace(decisionID)
		if decisionID == "" {
			decisionID = uuid.NewString()
			payload["decision_id"] = decisionID
			updatedRaw, err := json.Marshal(payload)
			if err != nil {
				return fmt.Errorf("encode upgraded worker_decision %s: %w", it.childSessionID, err)
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE worker_decisions SET decision_json = ? WHERE child_session_id = ?`,
				string(updatedRaw), it.childSessionID,
			); err != nil {
				return fmt.Errorf("update upgraded worker_decision %s: %w", it.childSessionID, err)
			}
		}
		parentID := strings.TrimSpace(it.parentSessionID)
		if parentID == "" {
			parentID = strings.TrimSpace(it.childSessionID)
		}
		question, _ := payload["question"].(string)
		blockerClass, _ := payload["blocker_class"].(string)
		options := extractStringSlice(payload["options"])
		artifactIDs := extractStringSlice(payload["artifact_ids"])
		if singleArt, _ := payload["artifact_id"].(string); strings.TrimSpace(singleArt) != "" {
			artifactIDs = append([]string{strings.TrimSpace(singleArt)}, artifactIDs...)
		}
		createdAt := time.Now().UTC()
		if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(it.createdAt)); err == nil {
			createdAt = parsed.UTC()
		}
		if _, err := questionledgers.RecordDecisionOpenedTx(ctx, tx, questionledgers.DecisionOpenInput{
			DecisionID:      decisionID,
			ParentSessionID: parentID,
			ChildSessionID:  strings.TrimSpace(it.childSessionID),
			JobID:           strings.TrimSpace(it.jobID),
			Round:           it.round,
			Question:        question,
			Options:         options,
			BlockerClass:    blockerClass,
			ArtifactIDs:     artifactIDs,
			CreatedAt:       createdAt,
		}); err != nil {
			return fmt.Errorf("backfill active decision %s: %w", decisionID, err)
		}
	}
	return nil
}

func extractStringSlice(raw any) []string {
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
