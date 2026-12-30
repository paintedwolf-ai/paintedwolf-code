package db

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"
)

// CloseShownFiresTx records that a stored message shows these fires of the
// session's subscriptions, in the transaction that stores it. A fire keeps the
// first message that showed it.
func CloseShownFiresTx(ctx context.Context, tx *sql.Tx, sessionID, messageID string, fires []string, at time.Time) error {
	for _, fire := range fires {
		if _, err := tx.ExecContext(ctx, `
UPDATE watch_query_deliveries SET shown_at = ?1, shown_ref = ?2
WHERE presentation_id = ?3 AND session_id = ?4 AND offered_at IS NOT NULL AND shown_at IS NULL`,
			timelayout.Format(at), messageID, fire, sessionID); err != nil {
			return fmt.Errorf("close shown subscription fire: %w", err)
		}
		// Reading a fire also tells of it.
		if _, err := New(tx).CloseOwedResult(ctx, CloseOwedResultParams{
			ClosedAt: NullString(timelayout.Format(at)), ClosedBy: NullString("wait"), ClosedRef: NullString(messageID),
			SessionID: sessionID, Kind: "watch_fire", SourceID: fire,
		}); err != nil {
			return fmt.Errorf("close owed subscription fire: %w", err)
		}
	}
	return nil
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
