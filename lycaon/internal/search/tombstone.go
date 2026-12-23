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
	const removed = `WITH listed AS (
			SELECT h.value AS handle, MIN(m.ts) AS ts FROM messages m, json_each(COALESCE(NULLIF(m.evidence_handles_json,''),'[]')) h
			WHERE m.session_id = ?1 AND m.ord >= ?2 AND m.role = 'tool' GROUP BY h.value
		), removed AS (
			SELECT handle, ts FROM listed UNION
			SELECT er.handle, listed.ts FROM evidence_records er JOIN listed ON json_extract(er.line_ranges,'$.minted_with') = listed.handle
			WHERE er.session_id = ?1 UNION
			SELECT er.handle, m.ts FROM messages m JOIN evidence_records er ON er.session_id = m.session_id
				AND json_extract(er.line_ranges,'$.held_call') = json_extract(NULLIF(m.tool_result_json,''),'$.process.handle')
			WHERE m.session_id = ?1 AND m.ord >= ?2 AND m.role = 'tool'
		) `
	if _, err := tx.ExecContext(ctx, removed+`DELETE FROM evidence_index
		WHERE session_id = ?1 AND source = 'tool' AND handle IN (SELECT handle FROM removed)`, sessionID, ord); err != nil {
		return fmt.Errorf("clear removed results: %w", err)
	}
	if _, err := tx.ExecContext(ctx, removed+`
		INSERT INTO evidence_index (id, project_id, source, hit_kind, session_id, root_session_id, handle, ts, tombstoned)
		SELECT 'removed:' || s.id || ':' || r.handle, s.project_id, 'tool', 'evidence', s.id, s.root_session_id, r.handle, MIN(r.ts), 1
		FROM removed r JOIN sessions s ON s.id = ?1
		GROUP BY r.handle`, sessionID, ord); err != nil {
		return fmt.Errorf("mark removed results: %w", err)
	}
	return nil
}
