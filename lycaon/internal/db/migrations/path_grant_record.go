package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db/migrations/grantrewrite"
)

//go:embed path_grant_record.sql
var pathGrantRecordSQL []byte

//go:embed path_grant_record.go
var pathGrantRecordGo []byte

//go:embed grantrewrite/path_grant_record.go
var pathGrantRecordRewriteGo []byte

func pathGrantRecordSource() []byte {
	out := make([]byte, 0, len(pathGrantRecordSQL)+len(pathGrantRecordGo)+len(pathGrantRecordRewriteGo))
	out = append(out, pathGrantRecordSQL...)
	out = append(out, pathGrantRecordGo...)
	out = append(out, pathGrantRecordRewriteGo...)
	return out
}

// PathGrantRecord rewrites stored write_root_chat, read_path_chat, granted_path,
// and legacy write_root/granted_path generic grants into unified generic_grant
// records carrying the path predicate, deduplicates same-checkpoint path grants,
// and rebuilds chat_grants with a CHECK constraint over the remaining kinds.
func PathGrantRecord() Part {
	return Part{
		Source:        pathGrantRecordSource(),
		RebuildTables: true,
		Apply:         applyPathGrantRecord,
		Writes:        pathGrantRecordWrites,
	}
}

func pathGrantRecordWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var bytes uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(pgsize), 0)
FROM dbstat WHERE name IN ('chat_grants', 'idx_chat_grants_id', 'checkpoints', 'approval_operations')`).Scan(&bytes); err != nil {
		return 0, err
	}
	return storageSum(bytes, bytes, recoveryStorageWriteBytes)
}

func applyPathGrantRecord(ctx context.Context, tx *sql.Tx) error {
	if err := rewriteChatGrantsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite chat_grants: %w", err)
	}
	if _, err := tx.ExecContext(ctx, string(pathGrantRecordSQL)); err != nil {
		return fmt.Errorf("rebuild chat_grants: %w", err)
	}
	if err := rewriteCheckpointsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite checkpoints: %w", err)
	}
	if err := rewriteApprovalOperationsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite approval_operations: %w", err)
	}
	return nil
}

type chatGrantRow struct {
	chatSessionID   string
	id              string
	checkpointID    string
	deltaJSON       string
	createdAt       string
	expiresAt       sql.NullString
	authorityFormat string
	authorityDigest string
	authorityBody   string
}

func rewriteChatGrantsTable(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT chat_session_id, id, checkpoint_id, delta_json, created_at, expires_at, authority_format, authority_digest, authority_body
FROM chat_grants ORDER BY chat_session_id ASC, checkpoint_id ASC, id ASC`)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	var all []chatGrantRow
	for rows.Next() {
		var r chatGrantRow
		if err := rows.Scan(&r.chatSessionID, &r.id, &r.checkpointID, &r.deltaJSON, &r.createdAt, &r.expiresAt, &r.authorityFormat, &r.authorityDigest, &r.authorityBody); err != nil {
			return err
		}
		all = append(all, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	type dedupKey struct {
		chatSessionID string
		checkpointID  string
		pathKey       string
	}
	type keptEntry struct {
		row           chatGrantRow
		existing      bool
		wasGeneric    bool
		rewrittenJSON string
		rewrittenBody string
		rewrittenDig  string
		changed       bool
	}
	keptByPath := map[dedupKey]keptEntry{}
	var deleteIDs [][2]string
	var updates []keptEntry
	var inserts []chatGrantRow

	for _, r := range all {
		wasGeneric := grantrewrite.DeltaKindFromJSON(r.deltaJSON) == "generic_grant"
		rewrittenList, changed, err := grantrewrite.PathDeltaJSON([]byte(r.deltaJSON))
		if err != nil {
			return fmt.Errorf("chat_grant %s: %w", r.id, err)
		}
		newBody, newDigest, bodyChanged := r.authorityBody, r.authorityDigest, false
		if r.authorityFormat == "native_approval_authority_v1" && r.authorityBody != "" {
			nb, nd, bc, err := grantrewrite.PathNativeAuthorityBody(r.authorityBody)
			if err != nil {
				return fmt.Errorf("chat_grant %s authority_body: %w", r.id, err)
			}
			if bc {
				newBody, newDigest, bodyChanged = nb, nd, true
			}
		}
		for idx, rawDelta := range rewrittenList {
			pathKey := grantrewrite.GenericGrantPathKeyJSON(rawDelta)
			row := r
			if idx > 0 {
				row.id = grantrewrite.DerivedExtraGrantID(r.id, idx)
				row.deltaJSON = string(rawDelta)
				row.authorityBody = newBody
				row.authorityDigest = newDigest
			}
			entry := keptEntry{
				row:           row,
				existing:      idx == 0,
				wasGeneric:    wasGeneric && idx == 0,
				rewrittenJSON: string(rawDelta),
				rewrittenBody: newBody,
				rewrittenDig:  newDigest,
				changed:       changed || bodyChanged,
			}
			if pathKey != "" {
				dk := dedupKey{chatSessionID: row.chatSessionID, checkpointID: row.checkpointID, pathKey: pathKey}
				if prev, exists := keptByPath[dk]; exists {
					if !prev.wasGeneric && entry.wasGeneric {
						if prev.existing {
							deleteIDs = append(deleteIDs, [2]string{prev.row.chatSessionID, prev.row.id})
						}
						keptByPath[dk] = entry
					} else if entry.existing {
						deleteIDs = append(deleteIDs, [2]string{row.chatSessionID, row.id})
					}
					continue
				}
				keptByPath[dk] = entry
			} else if entry.existing {
				if entry.changed {
					updates = append(updates, entry)
				}
			} else {
				inserts = append(inserts, row)
			}
		}
	}
	for _, entry := range keptByPath {
		if entry.existing {
			if entry.changed {
				updates = append(updates, entry)
			}
		} else {
			inserts = append(inserts, entry.row)
		}
	}
	for _, pair := range deleteIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM chat_grants WHERE chat_session_id = ? AND id = ?`, pair[0], pair[1]); err != nil {
			return err
		}
	}
	for _, u := range updates {
		if _, err := tx.ExecContext(ctx, `UPDATE chat_grants SET delta_json = ?, authority_digest = ?, authority_body = ? WHERE chat_session_id = ? AND id = ?`,
			u.rewrittenJSON, u.rewrittenDig, u.rewrittenBody, u.row.chatSessionID, u.row.id); err != nil {
			return err
		}
	}
	for _, ins := range inserts {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at, expires_at, authority_format, authority_digest, authority_body)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			ins.chatSessionID, ins.id, ins.checkpointID, ins.deltaJSON, ins.createdAt, ins.expiresAt, ins.authorityFormat, ins.authorityDigest, ins.authorityBody); err != nil {
			return err
		}
	}
	return nil
}

type checkpointAuthorityRow struct {
	id              string
	payloadJSON     sql.NullString
	authorityFormat string
	authorityDigest string
	authorityBody   string
}

func rewriteCheckpointsTable(ctx context.Context, tx *sql.Tx) error {
	after := ""
	for {
		batch, err := readCheckpointAuthorityBatch(ctx, tx, after)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, item := range batch {
			newPayload := item.payloadJSON
			payloadChanged := false
			if item.payloadJSON.Valid && strings.TrimSpace(item.payloadJSON.String) != "" {
				np, pc, err := grantrewrite.PathCheckpointPayloadJSON([]byte(item.payloadJSON.String))
				if err != nil {
					return fmt.Errorf("checkpoint %s payload_json: %w", item.id, err)
				}
				if pc {
					newPayload = sql.NullString{String: string(np), Valid: true}
					payloadChanged = true
				}
			}
			newBody, newDigest, bodyChanged := item.authorityBody, item.authorityDigest, false
			if item.authorityFormat == "native_approval_authority_v1" && item.authorityBody != "" {
				nb, nd, bc, err := grantrewrite.PathNativeAuthorityBody(item.authorityBody)
				if err != nil {
					return fmt.Errorf("checkpoint %s authority_body: %w", item.id, err)
				}
				if bc {
					newBody, newDigest, bodyChanged = nb, nd, true
				}
			}
			if payloadChanged || bodyChanged {
				if _, err := tx.ExecContext(ctx, `UPDATE checkpoints SET payload_json = ?, authority_digest = ?, authority_body = ? WHERE id = ?`,
					newPayload, newDigest, newBody, item.id); err != nil {
					return err
				}
			}
		}
		after = batch[len(batch)-1].id
	}
}

func readCheckpointAuthorityBatch(ctx context.Context, tx *sql.Tx, after string) (batch []checkpointAuthorityRow, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, payload_json, authority_format, authority_digest, authority_body
FROM checkpoints
WHERE kind = 'tool_approval' AND id > ?
ORDER BY id LIMIT 32`, after)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var r checkpointAuthorityRow
		if err := rows.Scan(&r.id, &r.payloadJSON, &r.authorityFormat, &r.authorityDigest, &r.authorityBody); err != nil {
			return nil, err
		}
		batch = append(batch, r)
	}
	return batch, rows.Err()
}

type approvalOpRow struct {
	checkpointID    string
	optionJSON      string
	authorityFormat string
	authorityDigest string
	authorityBody   string
}

func rewriteApprovalOperationsTable(ctx context.Context, tx *sql.Tx) error {
	after := ""
	for {
		batch, err := readApprovalOpBatch(ctx, tx, after)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, item := range batch {
			newOption, optChanged := item.optionJSON, false
			if strings.TrimSpace(item.optionJSON) != "" {
				no, oc, err := grantrewrite.PathOptionJSON([]byte(item.optionJSON))
				if err != nil {
					return fmt.Errorf("approval_operation %s option_json: %w", item.checkpointID, err)
				}
				if oc {
					newOption, optChanged = string(no), true
				}
			}
			newBody, newDigest, bodyChanged := item.authorityBody, item.authorityDigest, false
			if item.authorityFormat == "native_approval_authority_v1" && item.authorityBody != "" {
				nb, nd, bc, err := grantrewrite.PathNativeAuthorityBody(item.authorityBody)
				if err != nil {
					return fmt.Errorf("approval_operation %s authority_body: %w", item.checkpointID, err)
				}
				if bc {
					newBody, newDigest, bodyChanged = nb, nd, true
				}
			}
			if optChanged || bodyChanged {
				if _, err := tx.ExecContext(ctx, `UPDATE approval_operations SET option_json = ?, authority_digest = ?, authority_body = ? WHERE checkpoint_id = ?`,
					newOption, newDigest, newBody, item.checkpointID); err != nil {
					return err
				}
			}
		}
		after = batch[len(batch)-1].checkpointID
	}
}

func readApprovalOpBatch(ctx context.Context, tx *sql.Tx, after string) (batch []approvalOpRow, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT checkpoint_id, option_json, authority_format, authority_digest, authority_body
FROM approval_operations
WHERE checkpoint_id > ?
ORDER BY checkpoint_id LIMIT 32`, after)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var r approvalOpRow
		if err := rows.Scan(&r.checkpointID, &r.optionJSON, &r.authorityFormat, &r.authorityDigest, &r.authorityBody); err != nil {
			return nil, err
		}
		batch = append(batch, r)
	}
	return batch, rows.Err()
}
