package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"
)

// CloseShownFiresTx records that the message ref shows these fires of the
// session's subscriptions, and those in the output of the jobs whose end it
// tells, in the transaction that stores it. A fire keeps the first message that
// showed it. It returns the fires it closed.
func CloseShownFiresTx(ctx context.Context, tx *sql.Tx, sessionID, ref string, fires, jobs []string, at time.Time) ([]string, error) {
	if len(fires)+len(jobs) == 0 {
		return nil, nil
	}
	named, err := json.Marshal(append([]string{}, fires...))
	if err != nil {
		return nil, err
	}
	ended, err := json.Marshal(append([]string{}, jobs...))
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
UPDATE watch_query_deliveries SET shown_at = ?1, shown_ref = ?2
WHERE session_id = ?3 AND offered_at IS NOT NULL AND shown_at IS NULL
  AND (presentation_id IN (SELECT value FROM json_each(?4)) OR job_handle IN (SELECT value FROM json_each(?5)))
RETURNING presentation_id`, timelayout.Format(at), ref, sessionID, string(named), string(ended))
	if err != nil {
		return nil, fmt.Errorf("close shown subscription fires: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var closed []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		closed = append(closed, id)
	}
	return closed, errors.Join(rows.Err(), rows.Close())
}

// ReopenShownFiresTx makes the fires waiting again whose message a rewind to
// anchorOrd cuts. It runs before the messages go.
func ReopenShownFiresTx(ctx context.Context, tx *sql.Tx, sessionID string, anchorOrd int64) error {
	if _, err := tx.ExecContext(ctx, `
UPDATE watch_query_deliveries SET shown_at = NULL, shown_ref = NULL
WHERE session_id = ?1 AND shown_ref IN (
    SELECT cut.id FROM session_entries cut WHERE cut.session_id = ?1 AND cut.ord >= ?2
)`, sessionID, anchorOrd); err != nil {
		return fmt.Errorf("reopen subscription fires for rewind: %w", err)
	}
	return nil
}
