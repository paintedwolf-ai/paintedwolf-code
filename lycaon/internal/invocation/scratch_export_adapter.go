package invocation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/scratchexport"
)

// ScratchExportOutcomeAdapter bridges scratchexport's OutcomeRecorder and
// OutcomeLookup contracts directly onto CT06's durable SQLite invocation_outcomes
// table without duplicating schema.
type ScratchExportOutcomeAdapter struct {
	store *OutcomeStore
}

// NewScratchExportOutcomeAdapter binds CT07 save_as durable outcome persistence
// and replay to CT06's OutcomeStore.
func NewScratchExportOutcomeAdapter(store *OutcomeStore) *ScratchExportOutcomeAdapter {
	if store == nil {
		return nil
	}
	return &ScratchExportOutcomeAdapter{store: store}
}

// RecordExportOutcome atomically persists CT07's final export outcome (including
// its bounded ResponseBody with continuation, metadata, warnings, or post-consumption
// export_error) into SQLite invocation_outcomes keyed by (session_id, receipt_id).
func (a *ScratchExportOutcomeAdapter) RecordExportOutcome(
	ctx context.Context,
	sessionID, invocationID string,
	outcome scratchexport.ExportOutcome,
) error {
	if a == nil || a.store == nil || a.store.db == nil {
		return fmt.Errorf("scratch export outcome adapter is not configured")
	}
	sessionID = strings.TrimSpace(sessionID)
	invocationID = strings.TrimSpace(invocationID)
	if sessionID == "" || invocationID == "" {
		return fmt.Errorf("session_id and invocation_id are required to record export outcome")
	}
	metaJSON, err := json.Marshal(outcome)
	if err != nil {
		return fmt.Errorf("marshal export outcome: %w", err)
	}
	status := "failed"
	relPath := ""
	sha := ""
	var size int64
	errCode := strings.TrimSpace(outcome.ErrorCode)
	if outcome.Succeeded {
		status = "succeeded"
		errCode = ""
		if outcome.Receipt != nil {
			relPath = outcome.Receipt.RelPath
			sha = outcome.Receipt.SHA256
			size = outcome.Receipt.Bytes
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// First try updating an existing invocation_outcomes row for this exact receipt.
	res, err := a.store.db.ExecContext(ctx, `
		UPDATE invocation_outcomes
		SET export_status = ?,
		    export_rel_path = ?,
		    export_sha256 = ?,
		    export_bytes = ?,
		    export_error_code = ?,
		    export_meta_json = ?,
		    updated_at = ?
		WHERE receipt_id = ? AND session_id = ?`,
		status, relPath, sha, size, errCode, string(metaJSON), now, invocationID, sessionID,
	)
	if err != nil {
		return fmt.Errorf("update invocation_outcomes export: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected > 0 {
		return nil
	}

	// If no invocation_outcomes row exists yet, materialize it atomically from
	// the authoritative invocation_receipts row for this occurrence.
	res, err = a.store.db.ExecContext(ctx, `
		INSERT INTO invocation_outcomes (
			receipt_id, session_id, project_id, assistant_message_id, tool_call_id,
			tool_name, view_name, args_digest, held_handle, held_state, outcome,
			blob_rel_path, blob_sha256, retained_bytes, facts_json, attribution_json,
			continuation_json, export_status, export_rel_path, export_sha256,
			export_bytes, export_error_code, export_meta_json, created_at, updated_at
		)
		SELECT
			id, session_id, project_id, assistant_message_id, tool_call_id,
			tool_name, '', args_digest, '', '', 'completed',
			'', '', 0, '', '',
			'', ?, ?, ?,
			?, ?, ?, ?, ?
		FROM invocation_receipts
		WHERE id = ? AND session_id = ?
		ON CONFLICT(receipt_id) DO UPDATE SET
			export_status = excluded.export_status,
			export_rel_path = excluded.export_rel_path,
			export_sha256 = excluded.export_sha256,
			export_bytes = excluded.export_bytes,
			export_error_code = excluded.export_error_code,
			export_meta_json = excluded.export_meta_json,
			updated_at = excluded.updated_at`,
		status, relPath, sha, size, errCode, string(metaJSON), now, now, invocationID, sessionID,
	)
	if err != nil {
		return fmt.Errorf("insert invocation_outcomes export: %w", err)
	}
	affected, _ = res.RowsAffected()
	if affected == 0 {
		return ErrOutcomeNotFound
	}
	return nil
}

// LookupExportOutcome retrieves a durable CT07 export outcome from SQLite
// invocation_outcomes for the exact (session_id, receipt_id) occurrence.
func (a *ScratchExportOutcomeAdapter) LookupExportOutcome(
	ctx context.Context,
	sessionID, invocationID string,
) (scratchexport.ExportOutcome, bool, error) {
	if a == nil || a.store == nil || a.store.db == nil {
		return scratchexport.ExportOutcome{}, false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	invocationID = strings.TrimSpace(invocationID)
	if sessionID == "" || invocationID == "" {
		return scratchexport.ExportOutcome{}, false, nil
	}
	var status, relPath, sha, errCode, metaJSON string
	var size int64
	err := a.store.db.QueryRowContext(ctx, `
		SELECT export_status, export_rel_path, export_sha256, export_bytes, export_error_code, export_meta_json
		FROM invocation_outcomes
		WHERE receipt_id = ? AND session_id = ? AND export_status IN ('succeeded', 'failed')`,
		invocationID, sessionID,
	).Scan(&status, &relPath, &sha, &size, &errCode, &metaJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return scratchexport.ExportOutcome{}, false, nil
	}
	if err != nil {
		return scratchexport.ExportOutcome{}, false, fmt.Errorf("lookup invocation_outcomes export: %w", err)
	}
	var out scratchexport.ExportOutcome
	if strings.TrimSpace(metaJSON) != "" {
		if uErr := json.Unmarshal([]byte(metaJSON), &out); uErr != nil {
			return scratchexport.ExportOutcome{}, false, fmt.Errorf("decode export_meta_json: %w", uErr)
		}
		return out, true, nil
	}
	out.Succeeded = status == "succeeded"
	out.ErrorCode = errCode
	if out.Succeeded && relPath != "" {
		out.Destination = "@scratch/" + relPath
		out.Receipt = &scratchexport.Receipt{
			SavedPath: "@scratch/" + relPath,
			RelPath:   relPath,
			SHA256:    sha,
			Bytes:     size,
			Complete:  true,
		}
	}
	return out, true, nil
}
