package editordoc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

type recoveryTable struct {
	name, id  string
	secondKey string
	columns   []string
}

var recoveryTables = []recoveryTable{
	{"editor_documents", "id", "", []string{"draft", "base_content"}},
	{"editor_replica_heads", "document_id", "", []string{"checkpoint", "published_checkpoint"}},
	{"editor_replica_receipts", "document_id", "operation_id", []string{"command_history"}},
	{"editor_replica_updates", "document_id", "revision", []string{"update_bytes"}},
	{"editor_document_changes", "document_id", "revision", []string{"undo_bytes"}},
	{"editor_document_snapshots", "document_id", "revision", []string{"payload"}},
	{"editor_mutations", "id", "", []string{"content", "before_bytes", "after_bytes", "response_json", "checkpoint", "before_checkpoint"}},
}

// SealLegacyRecovery rewrites older editor rows in the startup migration transaction.
// Read one record at a time so a large history does not accumulate in memory.
func (s *Store) SealLegacyRecovery(ctx context.Context, tx *sql.Tx) (bool, error) {
	if s.memory {
		return false, nil
	}
	// An RC profile may have used both kinds of writer before the schema fence.
	var priorSealing bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM store_meta WHERE key='recovery-storage/editor-v1' AND value IN ('complete','compact'))").Scan(&priorSealing); err != nil {
		return false, err
	}
	var touched bool
	for _, table := range recoveryTables {
		changed, err := s.sealLegacyTable(ctx, tx, table, priorSealing)
		if err != nil {
			return false, fmt.Errorf("seal %s: %w", table.name, err)
		}
		touched = touched || changed
	}
	return touched, nil
}

func (s *Store) sealLegacyTable(ctx context.Context, tx *sql.Tx, table recoveryTable, priorSealing bool) (bool, error) {
	key := table.id
	revSQL := "0"
	filter := table.id + "=?"
	after := table.id + ">?"
	if table.secondKey != "" {
		key += "," + table.secondKey
		revSQL = table.secondKey
		filter += " AND " + table.secondKey + "=?"
		after = "(" + key + ")>(?,?)"
	}
	query := "SELECT " + table.id + "," + revSQL + "," + strings.Join(table.columns, ",") + " FROM " + table.name
	ordered := " ORDER BY " + key + " LIMIT 1"
	next := query + ordered
	var args []any
	var id string
	var second any
	var touched bool
	values := make([]any, len(table.columns))
	targets := []any{&id, &second}
	for i := range values {
		targets = append(targets, &values[i])
	}
	for {
		err := tx.QueryRowContext(ctx, next, args...).Scan(targets...)
		if errors.Is(err, sql.ErrNoRows) {
			return touched, nil
		}
		if err != nil {
			return false, err
		}
		args = []any{id}
		var rev *int64
		if table.secondKey != "" {
			args = append(args, second)
		}
		if revision, ok := second.(int64); ok && table.secondKey == "revision" {
			rev = &revision
		}
		var sets []string
		var bound []any
		for i, col := range table.columns {
			binding := col
			if col == "command_history" {
				binding = commandHistoryBinding(second.(string))
			}
			if table.name == "editor_mutations" {
				binding = "mutation_" + col
			}
			if col == "payload" {
				binding = "snapshot_payload"
			}
			var cell recoveryCell
			var raw []byte
			switch v := values[i].(type) {
			case nil:
				continue
			case string:
				if v == "" {
					continue
				}
				cell = s.text(ctx, &id, binding, &v)
				raw = []byte(v)
			case []byte:
				if len(v) == 0 {
					continue
				}
				cell = s.bytes(ctx, &id, rev, binding, &v)
				raw = v
			default:
				return false, fmt.Errorf("unexpected storage type %T for %s", v, col)
			}
			if priorSealing {
				if _, err := cell.decodeEnvelope(raw); err == nil {
					if _, err = cell.open(raw); err == nil {
						continue
					} else if !errors.Is(err, ErrRecoveryUnavailable) {
						return false, err
					}
					// This could be a foreign-device envelope or legacy text that
					// resembles one. Keep the original bytes protected, and make
					// the normal reader require source recovery or re-entry.
					cell.quarantined = true
				}
			}
			sets = append(sets, col+"=?")
			bound = append(bound, cell)
		}
		if len(sets) > 0 {
			// Identifiers come from recoveryTables. Record data uses SQL parameters.
			statement := "UPDATE " + table.name + " SET " + strings.Join(sets, ",") + " WHERE " + filter //nolint:gosec // Only fixed schema identifiers form the statement.
			if _, err = tx.ExecContext(ctx, statement, append(bound, args...)...); err != nil {
				return false, err
			}
		}
		touched = true
		next = query + " WHERE " + after + ordered
	}
}
