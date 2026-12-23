package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
)

// closeOwedByDeliveryTx closes what the session is owed for the finishes this
// delivery tells it about, in the delivery's own transaction. Evidence without
// an identity, withheld or cut, closes nothing.
func closeOwedByDeliveryTx(ctx context.Context, tx *sql.Tx, sessionID, deliveryID string) error {
	told, err := deliveredFinishesTx(ctx, tx, deliveryID)
	if err != nil || len(told) == 0 {
		return err
	}
	open, err := owedresults.Open(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	var shown []owedresults.Occurrence
	for _, row := range open {
		for _, finish := range told {
			// A later finish of the same source is news the match did not hold.
			if finish.kind == row.Kind && finish.sourceID == row.SourceID && !row.OpenedAt.After(finish.matchedAt) {
				shown = append(shown, row.Occurrence)
				break
			}
		}
	}
	if len(shown) == 0 {
		return nil
	}
	_, err = owedresults.CloseTx(ctx, tx, sessionID, owedresults.ClosedBySubscription, deliveryID, shown)
	return err
}

type deliveredFinish struct {
	kind      owedresults.Kind
	sourceID  string
	matchedAt time.Time
}

func deliveredFinishesTx(ctx context.Context, tx *sql.Tx, deliveryID string) ([]deliveredFinish, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT source_kind, outcome, evidence_json, created_at FROM watch_matches WHERE delivery_id = ?`, deliveryID)
	if err != nil {
		return nil, fmt.Errorf("read delivered matches: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var finishes []deliveredFinish
	for rows.Next() {
		var sourceKind, outcome, evidence, createdAt string
		if err := rows.Scan(&sourceKind, &outcome, &evidence, &createdAt); err != nil {
			return nil, err
		}
		kind, sourceID := finishedSource(sourceKind, outcome, evidence)
		if sourceID == "" {
			continue
		}
		matchedAt, err := db.ParseTime(createdAt)
		if err != nil {
			return nil, fmt.Errorf("delivered match time: %w", err)
		}
		finishes = append(finishes, deliveredFinish{kind: kind, sourceID: sourceID, matchedAt: matchedAt})
	}
	return finishes, rows.Err()
}

// finishedSource names the finish a match is evidence of; empty for an
// observation of work still running.
func finishedSource(sourceKind, outcome, evidence string) (owedresults.Kind, string) {
	var ids struct {
		JobID  string `json:"job_id"`
		ScanID string `json:"scan_id"`
		Handle string `json:"handle"`
	}
	if json.Unmarshal([]byte(evidence), &ids) != nil {
		return "", ""
	}
	switch sourceKind {
	case "worker_decision_needed":
		return owedresults.KindWorkerQuestion, ids.JobID
	case "worker_failed":
		return owedresults.KindWorkerResult, ids.JobID
	case "next_worker_done":
		switch outcome {
		case "needs_decision":
			return owedresults.KindWorkerQuestion, ids.JobID
		case "notice", "message":
			return "", ""
		default:
			return owedresults.KindWorkerResult, ids.JobID
		}
	case "scan_done":
		return owedresults.KindScan, ids.ScanID
	case ConditionProcessDone:
		return owedresults.KindProcess, ids.Handle
	default:
		return "", ""
	}
}
