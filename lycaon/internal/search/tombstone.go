package search

import (
	"context"
	"database/sql"
	"fmt"
)

// TombstoneRemovedResults marks every recorded result whose tool message is
// about to be deleted, from ord on. Its record outlives the message, so
// without the mark nothing would say that the result was removed.
func TombstoneRemovedResults(ctx context.Context, tx *sql.Tx, sessionID string, ord int64) error {
	const removed = `SELECT h.value FROM messages m, json_each(COALESCE(NULLIF(m.evidence_handles_json,''),'[]')) h
		WHERE m.session_id = ?1 AND m.ord >= ?2 AND m.role = 'tool'`
	if _, err := tx.ExecContext(ctx, `DELETE FROM evidence_index
		WHERE session_id = ?1 AND source = 'tool' AND handle IN (`+removed+`)`, sessionID, ord); err != nil {
		return fmt.Errorf("clear removed results: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO evidence_index (id, project_id, source, hit_kind, session_id, root_session_id, handle, ts, tombstoned)
		SELECT 'removed:' || m.session_id || ':' || h.value, s.project_id, 'tool', 'evidence', m.session_id, s.root_session_id, h.value, MIN(m.ts), 1
		FROM messages m JOIN sessions s ON s.id = m.session_id, json_each(COALESCE(NULLIF(m.evidence_handles_json,''),'[]')) h
		WHERE m.session_id = ?1 AND m.ord >= ?2 AND m.role = 'tool'
		GROUP BY h.value`, sessionID, ord); err != nil {
		return fmt.Errorf("mark removed results: %w", err)
	}
	return nil
}
