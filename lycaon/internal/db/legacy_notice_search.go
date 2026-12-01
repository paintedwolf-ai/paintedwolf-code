package db

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/messageview"
)

// LegacyNoticePredicate identifies a trusted historical diagnostic on messages AS m.
// The raw body remains available to diagnostic readers.
const LegacyNoticePredicate = `m.role = 'assistant' AND m.origin = 'host' AND m.visibility = 'transcript'
	AND EXISTS (SELECT 1 FROM json_each(NULLIF(m.content_parts_json, '')) AS part
		WHERE json_extract(part.value, '$.source') = 'output_truncated'
		AND json_extract(part.value, '$.origin') = 'host'
		AND json_extract(part.value, '$.authority') = 'none'
		AND json_extract(part.value, '$.trust_tier') = 'trusted')`

// Repair only derived message snippets. The existing FTS triggers replace the
// old search terms in the same transaction as the one-time completion marker.
func repairLegacyNoticeSearch(ctx context.Context, writer *sql.DB) error {
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	claimed, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO store_meta(key, value) VALUES ('search_host_notice_projection', '1')")
	if err != nil {
		return err
	}
	count, err := claimed.RowsAffected()
	if err != nil || count == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE evidence_index SET snippet = ?, truncated = 0
		WHERE source = 'message' AND hit_kind = 'message' AND role = 'assistant'
		AND message_id IN (SELECT m.id FROM messages m WHERE `+LegacyNoticePredicate+`)`, messageview.UnconfirmedStepNotice); err != nil {
		return err
	}
	return tx.Commit()
}
