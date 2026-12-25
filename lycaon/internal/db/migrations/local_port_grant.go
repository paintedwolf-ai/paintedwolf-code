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

//go:embed local_port_grant.sql
var localPortGrantSQL []byte

//go:embed local_port_grant.go
var localPortGrantGo []byte

//go:embed grantrewrite/local_port_grant.go
var localPortGrantRewriteGo []byte

func localPortGrantSource() []byte {
	out := make([]byte, 0, len(localPortGrantSQL)+len(localPortGrantGo)+len(localPortGrantRewriteGo))
	out = append(out, localPortGrantSQL...)
	out = append(out, localPortGrantGo...)
	out = append(out, localPortGrantRewriteGo...)
	return out
}

// LocalPortGrant rewrites stored local_listen_chat and loopback_connect_chat
// deltas into unified generic_grant records carrying a local_port predicate,
// merges same-checkpoint listen+connect rows for the same port into one grant
// with both directions, and rebuilds chat_grants with a CHECK constraint
// dropping the two retired kinds.
func LocalPortGrant() Part {
	return Part{
		Source:        localPortGrantSource(),
		RebuildTables: true,
		Apply:         applyLocalPortGrant,
		Writes:        localPortGrantWrites,
	}
}

func localPortGrantWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var bytes uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(pgsize), 0)
FROM dbstat WHERE name IN ('chat_grants', 'idx_chat_grants_id', 'checkpoints', 'approval_operations')`).Scan(&bytes); err != nil {
		return 0, err
	}
	return storageSum(bytes, bytes, recoveryStorageWriteBytes)
}

func applyLocalPortGrant(ctx context.Context, tx *sql.Tx) error {
	if err := rewriteLocalPortChatGrantsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite chat_grants: %w", err)
	}
	if _, err := tx.ExecContext(ctx, string(localPortGrantSQL)); err != nil {
		return fmt.Errorf("rebuild chat_grants: %w", err)
	}
	if err := rewriteLocalPortCheckpointsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite checkpoints: %w", err)
	}
	if err := rewriteLocalPortApprovalOperationsTable(ctx, tx); err != nil {
		return fmt.Errorf("rewrite approval_operations: %w", err)
	}
	return nil
}

func rewriteLocalPortChatGrantsTable(ctx context.Context, tx *sql.Tx) error {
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

	type mergeKey struct {
		chatSessionID string
		checkpointID  string
		anyPort       bool
		port          int
	}
	type keptPortEntry struct {
		row           chatGrantRow
		deltaMap      map[string]any
		rewrittenBody string
		rewrittenDig  string
		expiresAt     sql.NullString
		changed       bool
		isInsert      bool
	}
	keptByPort := map[mergeKey]*keptPortEntry{}
	var deleteIDs [][2]string
	var nonPortUpdates []keptPortEntry
	var keptOrder []mergeKey

	addEntry := func(r chatGrantRow, dm map[string]any, body, digest string, changed, isInsert bool) {
		spec, isPort := grantrewrite.LocalPortSpecFromDeltaMap(dm)
		if !isPort {
			if changed && !isInsert {
				nonPortUpdates = append(nonPortUpdates, keptPortEntry{
					row: r, deltaMap: dm, rewrittenBody: body, rewrittenDig: digest, expiresAt: r.expiresAt, changed: true,
				})
			}
			return
		}
		mk := mergeKey{chatSessionID: r.chatSessionID, checkpointID: r.checkpointID, anyPort: spec.AnyPort, port: spec.Port}
		if prev, exists := keptByPort[mk]; exists {
			grantrewrite.MergeLocalPortDeltaMaps(prev.deltaMap, dm)
			prev.expiresAt = earlierNullExpiry(prev.expiresAt, r.expiresAt)
			prev.changed = true
			if !isInsert {
				deleteIDs = append(deleteIDs, [2]string{r.chatSessionID, r.id})
			}
			return
		}
		entry := &keptPortEntry{
			row: r, deltaMap: dm, rewrittenBody: body, rewrittenDig: digest, expiresAt: r.expiresAt,
			changed: changed, isInsert: isInsert,
		}
		keptByPort[mk] = entry
		keptOrder = append(keptOrder, mk)
	}

	for _, r := range all {
		rewrittenList, changed, err := grantrewrite.LocalPortDeltaJSON([]byte(r.deltaJSON))
		if err != nil {
			return fmt.Errorf("chat_grant %s: %w", r.id, err)
		}
		newBody, newDigest, bodyChanged := r.authorityBody, r.authorityDigest, false
		if r.authorityFormat == "native_approval_authority_v1" && r.authorityBody != "" {
			nb, nd, bc, err := grantrewrite.LocalPortNativeAuthorityBody(r.authorityBody)
			if err != nil {
				return fmt.Errorf("chat_grant %s authority_body: %w", r.id, err)
			}
			newBody, newDigest, bodyChanged = nb, nd, bc
		}
		for idx, dm := range rewrittenList {
			if idx == 0 {
				addEntry(r, dm, newBody, newDigest, changed || bodyChanged, false)
				continue
			}
			extra := r
			extra.id = grantrewrite.DerivedExtraGrantID(r.id, idx)
			addEntry(extra, dm, newBody, newDigest, true, true)
		}
	}

	for _, pair := range deleteIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM chat_grants WHERE chat_session_id = ? AND id = ?`, pair[0], pair[1]); err != nil {
			return err
		}
	}
	for _, u := range nonPortUpdates {
		enc, err := json.Marshal(u.deltaMap)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE chat_grants SET delta_json = ?, authority_digest = ?, authority_body = ? WHERE chat_session_id = ? AND id = ?`,
			string(enc), u.rewrittenDig, u.rewrittenBody, u.row.chatSessionID, u.row.id); err != nil {
			return err
		}
	}
	for _, mk := range keptOrder {
		entry := keptByPort[mk]
		if !entry.changed {
			continue
		}
		enc, err := json.Marshal(entry.deltaMap)
		if err != nil {
			return err
		}
		if entry.isInsert {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO chat_grants (chat_session_id, id, checkpoint_id, delta_json, created_at, expires_at, authority_format, authority_digest, authority_body)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				entry.row.chatSessionID, entry.row.id, entry.row.checkpointID, string(enc), entry.row.createdAt, entry.expiresAt, entry.row.authorityFormat, entry.rewrittenDig, entry.rewrittenBody); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE chat_grants SET delta_json = ?, expires_at = ?, authority_digest = ?, authority_body = ? WHERE chat_session_id = ? AND id = ?`,
			string(enc), entry.expiresAt, entry.rewrittenDig, entry.rewrittenBody, entry.row.chatSessionID, entry.row.id); err != nil {
			return err
		}
	}
	return nil
}

func earlierNullExpiry(a, b sql.NullString) sql.NullString {
	if !a.Valid {
		return b
	}
	if !b.Valid {
		return a
	}
	if b.String < a.String {
		return b
	}
	return a
}

func rewriteLocalPortCheckpointsTable(ctx context.Context, tx *sql.Tx) error {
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
				np, pc, err := grantrewrite.LocalPortCheckpointPayloadJSON([]byte(item.payloadJSON.String))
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
				nb, nd, bc, err := grantrewrite.LocalPortNativeAuthorityBody(item.authorityBody)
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

func rewriteLocalPortApprovalOperationsTable(ctx context.Context, tx *sql.Tx) error {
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
				no, oc, err := grantrewrite.LocalPortOptionJSON([]byte(item.optionJSON))
				if err != nil {
					return fmt.Errorf("approval_operation %s option_json: %w", item.checkpointID, err)
				}
				if oc {
					newOption, optChanged = string(no), true
				}
			}
			newBody, newDigest, bodyChanged := item.authorityBody, item.authorityDigest, false
			if item.authorityFormat == "native_approval_authority_v1" && item.authorityBody != "" {
				nb, nd, bc, err := grantrewrite.LocalPortNativeAuthorityBody(item.authorityBody)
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
