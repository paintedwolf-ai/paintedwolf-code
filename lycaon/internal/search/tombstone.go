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
	const removed = `WITH gone AS (
			SELECT ts, COALESCE(NULLIF(evidence_handles_json,''),'[]') AS handles,
				json_extract(NULLIF(tool_result_json,''),'$.process.handle') AS held_call,
				json_extract(NULLIF(tool_result_json,''),'$.command_program.id') AS program
			FROM messages WHERE session_id = ?1 AND ord >= ?2 AND role = 'tool'
		), listed AS (
			SELECT h.value AS handle, MIN(gone.ts) AS ts FROM gone, json_each(gone.handles) h GROUP BY h.value
		), removed AS (
			SELECT ?1 AS session_id, handle, ts FROM listed UNION
			SELECT er.session_id, er.handle, listed.ts FROM evidence_records er
				JOIN listed ON json_extract(er.line_ranges,'$.minted_with') = listed.handle
			WHERE er.session_id = ?1 AND json_extract(er.line_ranges,'$.minted_in') IS NULL UNION
			SELECT er.session_id, er.handle, gone.ts FROM evidence_records er
				JOIN gone ON json_extract(er.line_ranges,'$.held_call') = gone.held_call
			WHERE er.session_id = ?1 UNION
			SELECT er.session_id, er.handle, gone.ts FROM evidence_records er
				JOIN gone ON json_extract(er.line_ranges,'$.program') = gone.program
			WHERE er.session_id IN (SELECT f.id FROM sessions f JOIN sessions s ON f.root_session_id = s.root_session_id WHERE s.id = ?1)
				AND NOT EXISTS (SELECT 1 FROM messages kept WHERE kept.session_id = ?1 AND kept.ord < ?2 AND kept.role = 'tool'
					AND json_extract(NULLIF(kept.tool_result_json,''),'$.command_program.id') = gone.program)
		) `
	if _, err := tx.ExecContext(ctx, removed+`DELETE FROM evidence_index
		WHERE source = 'tool' AND (session_id, handle) IN (SELECT session_id, handle FROM removed)`, sessionID, ord); err != nil {
		return fmt.Errorf("clear removed results: %w", err)
	}
	if _, err := tx.ExecContext(ctx, removed+`
		INSERT INTO evidence_index (id, project_id, source, hit_kind, session_id, root_session_id, handle, ts, tombstoned)
		SELECT 'removed:' || s.id || ':' || r.handle, s.project_id, 'tool', 'evidence', s.id, s.root_session_id, r.handle, MIN(r.ts), 1
		FROM removed r JOIN sessions s ON s.id = r.session_id
		GROUP BY s.id, r.handle`, sessionID, ord); err != nil {
		return fmt.Errorf("mark removed results: %w", err)
	}
	return nil
}
