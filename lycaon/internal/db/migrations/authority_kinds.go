package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db/migrations/grantrewrite"
)

//go:embed authority_kinds.sql
var authorityKindsSQL []byte

//go:embed authority_kinds.go
var authorityKindsGo []byte

//go:embed grantrewrite/authority_kinds.go
var authorityKindsRewriteGo []byte

func authorityKindsSource() []byte {
	out := make([]byte, 0, len(authorityKindsSQL)+len(authorityKindsGo)+len(authorityKindsRewriteGo))
	out = append(out, authorityKindsSQL...)
	out = append(out, authorityKindsGo...)
	out = append(out, authorityKindsRewriteGo...)
	return out
}

// AuthorityKinds renames generic_grant to grant and rewrites any remaining
// retired authority kinds in chat_grants and stored plans (checkpoints,
// approval_operations, and native_approval_authority_v1 bodies), strips retired
// delta fields, and rebuilds chat_grants to allow only grant and ask_quiet.
func AuthorityKinds() Part {
	return Part{
		Source:        authorityKindsSource(),
		RebuildTables: true,
		Apply:         applyAuthorityKinds,
		Writes:        authorityKindsWrites,
	}
}

func authorityKindsWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var bytes uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(pgsize), 0)
FROM dbstat WHERE name IN ('chat_grants', 'idx_chat_grants_id', 'checkpoints', 'approval_operations')`).Scan(&bytes); err != nil {
		return 0, err
	}
	return storageSum(bytes, bytes, recoveryStorageWriteBytes)
}

func applyAuthorityKinds(ctx context.Context, tx *sql.Tx) error {
	if err := rewriteAuthorityKindsChatGrantsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite chat_grants: %w", err)
	}
	if err := rewriteAuthorityKindsCheckpointsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite checkpoints: %w", err)
	}
	if err := rewriteAuthorityKindsApprovalOperationsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite approval_operations: %w", err)
	}
	return nil
}

func rewriteAuthorityKindsChatGrantsTable(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, `SELECT chat_session_id, id, checkpoint_id, delta_json, created_at, expires_at, authority_format, authority_digest, authority_body
FROM chat_grants ORDER BY chat_session_id ASC, id ASC`)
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
	if _, err := tx.ExecContext(ctx, string(authorityKindsSQL)); err != nil {
		return fmt.Errorf("create chat_grants_new: %w", err)
	}
	for _, r := range all {
		rewritten, _, err := grantrewrite.AuthorityKindsDeltaJSON([]byte(r.deltaJSON))
		if err != nil {
			return fmt.Errorf("chat_grant %s: %w", r.id, err)
		}
		newBody, newDigest := r.authorityBody, r.authorityDigest
		if r.authorityFormat == "native_approval_authority_v1" && r.authorityBody != "" {
			nb, nd, bc, err := grantrewrite.AuthorityKindsNativeAuthorityBody(r.authorityBody)
			if err != nil {
				return fmt.Errorf("chat_grant %s authority_body: %w", r.id, err)
			}
			if bc {
				newBody, newDigest = nb, nd
			}
		}
		for idx, item := range rewritten {
			enc, err := json.Marshal(item)
			if err != nil {
				return err
			}
			rowID := r.id
			if len(rewritten) > 1 {
				if g, _ := item["grant"].(map[string]any); g != nil {
					if gid, _ := g["id"].(string); strings.TrimSpace(gid) != "" {
						rowID = strings.TrimSpace(gid)
					}
				}
				if idx > 0 && rowID == r.id {
					rowID = fmt.Sprintf("%s_%d", r.id, idx)
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO chat_grants_new
(chat_session_id, id, checkpoint_id, delta_json, created_at, expires_at, authority_format, authority_digest, authority_body)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				r.chatSessionID, rowID, r.checkpointID, string(enc), r.createdAt, r.expiresAt, r.authorityFormat, newDigest, newBody); err != nil {
				return fmt.Errorf("insert chat_grant %s: %w", rowID, err)
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE chat_grants;
ALTER TABLE chat_grants_new RENAME TO chat_grants;
CREATE INDEX idx_chat_grants_id ON chat_grants(id);`); err != nil {
		return fmt.Errorf("swap chat_grants: %w", err)
	}
	return nil
}

func rewriteAuthorityKindsCheckpointsTable(ctx context.Context, tx *sql.Tx) error {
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
				np, pc, err := grantrewrite.AuthorityKindsCheckpointPayloadJSON([]byte(item.payloadJSON.String))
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
				nb, nd, bc, err := grantrewrite.AuthorityKindsNativeAuthorityBody(item.authorityBody)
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

func rewriteAuthorityKindsApprovalOperationsTable(ctx context.Context, tx *sql.Tx) error {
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
				no, oc, err := grantrewrite.AuthorityKindsOptionJSON([]byte(item.optionJSON))
				if err != nil {
					return fmt.Errorf("approval_operation %s option_json: %w", item.checkpointID, err)
				}
				if oc {
					newOption, optChanged = string(no), true
				}
			}
			newBody, newDigest, bodyChanged := item.authorityBody, item.authorityDigest, false
			if item.authorityFormat == "native_approval_authority_v1" && item.authorityBody != "" {
				nb, nd, bc, err := grantrewrite.AuthorityKindsNativeAuthorityBody(item.authorityBody)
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
