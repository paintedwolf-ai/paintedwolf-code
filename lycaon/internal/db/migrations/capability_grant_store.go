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

//go:embed capability_grant_store.sql
var capabilityGrantStoreSQL []byte

//go:embed capability_grant_store.go
var capabilityGrantStoreGo []byte

//go:embed grantrewrite/capability_grant_store.go
var capabilityGrantStoreRewriteGo []byte

func capabilityGrantStoreSource() []byte {
	out := make([]byte, 0, len(capabilityGrantStoreSQL)+len(capabilityGrantStoreGo)+len(capabilityGrantStoreRewriteGo))
	out = append(out, capabilityGrantStoreSQL...)
	out = append(out, capabilityGrantStoreGo...)
	out = append(out, capabilityGrantStoreRewriteGo...)
	return out
}

// CapabilityGrantStore rewrites stored socket_chat and direct_ip_chat deltas in
// chat_grants and stored plans into unified generic_grant records carrying typed
// subjects, rewrites permit kinds in stored plans to scope=once grants with the
// same identity fields, and rebuilds chat_grants dropping socket_chat and
// direct_ip_chat from its CHECK constraint.
func CapabilityGrantStore() Part {
	return Part{
		Source:        capabilityGrantStoreSource(),
		RebuildTables: true,
		Apply:         applyCapabilityGrantStore,
		Writes:        capabilityGrantStoreWrites,
	}
}

func capabilityGrantStoreWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var bytes uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(pgsize), 0)
FROM dbstat WHERE name IN ('chat_grants', 'idx_chat_grants_id', 'checkpoints', 'approval_operations')`).Scan(&bytes); err != nil {
		return 0, err
	}
	return storageSum(bytes, bytes, recoveryStorageWriteBytes)
}

func applyCapabilityGrantStore(ctx context.Context, tx *sql.Tx) error {
	if err := rewriteCapabilityChatGrantsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite chat_grants: %w", err)
	}
	if _, err := tx.ExecContext(ctx, string(capabilityGrantStoreSQL)); err != nil {
		return fmt.Errorf("rebuild chat_grants: %w", err)
	}
	if err := rewriteCapabilityCheckpointsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite checkpoints: %w", err)
	}
	if err := rewriteCapabilityApprovalOperationsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite approval_operations: %w", err)
	}
	return nil
}

func rewriteCapabilityChatGrantsTable(ctx context.Context, tx *sql.Tx) error {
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
	for _, r := range all {
		rewritten, changed, err := grantrewrite.CapabilityDeltaJSON([]byte(r.deltaJSON))
		if err != nil {
			return fmt.Errorf("chat_grant %s: %w", r.id, err)
		}
		newBody, newDigest, bodyChanged := r.authorityBody, r.authorityDigest, false
		if r.authorityFormat == "native_approval_authority_v1" && r.authorityBody != "" {
			nb, nd, bc, err := grantrewrite.CapabilityNativeAuthorityBody(r.authorityBody)
			if err != nil {
				return fmt.Errorf("chat_grant %s authority_body: %w", r.id, err)
			}
			newBody, newDigest, bodyChanged = nb, nd, bc
		}
		if !changed && !bodyChanged {
			continue
		}
		enc, err := json.Marshal(rewritten)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE chat_grants SET delta_json = ?, authority_digest = ?, authority_body = ? WHERE chat_session_id = ? AND id = ?`,
			string(enc), newDigest, newBody, r.chatSessionID, r.id); err != nil {
			return err
		}
	}
	return nil
}

func rewriteCapabilityCheckpointsTable(ctx context.Context, tx *sql.Tx) error {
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
				np, pc, err := grantrewrite.CapabilityCheckpointPayloadJSON([]byte(item.payloadJSON.String))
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
				nb, nd, bc, err := grantrewrite.CapabilityNativeAuthorityBody(item.authorityBody)
				if err != nil {
					return fmt.Errorf("checkpoint %s authority_body: %w", item.id, err)
				}
				newBody, newDigest, bodyChanged = nb, nd, bc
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

func rewriteCapabilityApprovalOperationsTable(ctx context.Context, tx *sql.Tx) error {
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
				no, oc, err := grantrewrite.CapabilityOptionJSON([]byte(item.optionJSON))
				if err != nil {
					return fmt.Errorf("approval_operation %s option_json: %w", item.checkpointID, err)
				}
				if oc {
					newOption, optChanged = string(no), true
				}
			}
			newBody, newDigest, bodyChanged := item.authorityBody, item.authorityDigest, false
			if item.authorityFormat == "native_approval_authority_v1" && item.authorityBody != "" {
				nb, nd, bc, err := grantrewrite.CapabilityNativeAuthorityBody(item.authorityBody)
				if err != nil {
					return fmt.Errorf("approval_operation %s authority_body: %w", item.checkpointID, err)
				}
				newBody, newDigest, bodyChanged = nb, nd, bc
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
