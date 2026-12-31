package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

// WinnerCommands names the ended commands whose report a wait's watch winner
// carries. Its worker and scan matches carry only the fact of the finish.
func WinnerCommands(report string) []string {
	var parsed watchWinnerReport
	if json.Unmarshal([]byte(report), &parsed) != nil {
		return nil
	}
	var commands []string
	for _, m := range parsed.Matches {
		if m.SourceKind != ConditionProcessDone {
			continue
		}
		if _, handle := finishedSource(m.SourceKind, m.Outcome, string(m.Evidence)); handle != "" && !slices.Contains(commands, handle) {
			commands = append(commands, handle)
		}
	}
	return commands
}

// shownTx reports whether the owner was already told of the finish m is evidence
// of, by another watch's delivery or by the message that closed what the session
// was owed, and names the one that told it.
func shownTx(ctx context.Context, tx *sql.Tx, owner Owner, m RecordedMatch) (string, bool, error) {
	if !tellsOfFinish(m) || m.OccurrenceID == "" {
		return "", false, nil
	}
	owner = owner.Normalized()
	var receipt string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(told.delivery_id, '') FROM watch_registrations wr
		JOIN watch_matches told ON told.watch_id = wr.watch_id
		WHERE wr.session_id = ? AND wr.owner_kind = ? AND COALESCE(wr.worker_job_id, '') = ?
		  AND told.source_occurrence_id = ? AND told.reservation_state = 'delivered' LIMIT 1`,
		owner.SessionID, string(owner.Kind), owner.WorkerJobID, m.OccurrenceID).Scan(&receipt)
	if err == nil {
		return receipt, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, fmt.Errorf("read delivered finish: %w", err)
	}
	kind, sourceID := finishedSource(m.SourceKind, m.Outcome, string(m.Evidence))
	if sourceID == "" {
		return "", false, nil
	}
	var createdAt string
	if err := tx.QueryRowContext(ctx, `SELECT created_at FROM watch_matches WHERE match_id = ?`, m.MatchID).Scan(&createdAt); err != nil {
		return "", false, fmt.Errorf("read match time: %w", err)
	}
	matchedAt, err := db.ParseTime(createdAt)
	if err != nil {
		return "", false, fmt.Errorf("match time: %w", err)
	}
	return owedresults.ShownTx(ctx, tx, owner.SessionID, kind, sourceID, matchedAt)
}

// retireIfShownTx settles a match recorded for a finish its owner already knows
// and reports whether it did.
func retireIfShownTx(ctx context.Context, tx *sql.Tx, watchID string, m RecordedMatch, now string) (bool, error) {
	reg, err := loadRegistrationByIDTx(ctx, tx, watchID)
	if err != nil {
		return false, err
	}
	receipt, shown, err := shownTx(ctx, tx, reg.Owner, m)
	if err != nil || !shown {
		return false, err
	}
	err = retireShownMatchTx(ctx, tx, &reg, m.MatchID, receipt, now)
	return err == nil, err
}

func retireShownMatchTx(ctx context.Context, tx *sql.Tx, reg *Registration, matchID, receipt, now string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE watch_matches
		SET reservation_state = 'delivered', delivery_id = NULLIF(?, ''), retained_ref = COALESCE(NULLIF(retained_ref, ''), ?)
		WHERE match_id = ? AND reservation_state = 'pending'`, receipt, receipt, matchID); err != nil {
		return err
	}
	return releaseTerminalSlotTx(ctx, tx, reg, now)
}

// tellsOfFinish reports whether a match is evidence of a finish
// that several watches can share, unlike what one watch observed for itself.
func tellsOfFinish(m RecordedMatch) bool {
	if isWholeSetInterrupt(m.OccurrenceID) {
		return false
	}
	switch m.SourceKind {
	case "worker_decision_needed", "worker_failed", "next_worker_done", "scan_done", ConditionProcessDone:
		return true
	default:
		return false
	}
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
