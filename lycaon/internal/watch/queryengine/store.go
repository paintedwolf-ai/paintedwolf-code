package queryengine

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sqlshape"
)

// ErrSubscriptionTerminal is returned by CommitEvaluationAtomic when the
// durable subscription row is already terminal (e.g. concurrently canceled),
// preventing a stale evaluation from overwriting durable cancellation.
var ErrSubscriptionTerminal = errors.New("subscription is already terminal in durable store")

// PendingDeliveryRecord binds a persisted DeliveryEnvelope to its owning
// subscription (which may already be terminal for a completed one-shot).
type PendingDeliveryRecord struct {
	Subscription *Subscription
	Envelope     DeliveryEnvelope
}

// DurableStore persists query subscription state, persistable retrieval
// handles, and pending deliveries in SQLite using single-transaction owner
// operations so a fresh Engine recovers cleanly across restarts.
type DurableStore interface {
	// RegisterAtomic reads the watermark (inside tx so retention cannot interleave),
	// applies it to sub via applyWM, and inserts the subscription + initial pin
	// in ONE atomic transaction.
	RegisterAtomic(ctx context.Context, sub *Subscription, applyWM func(tx *sql.Tx) error) error
	// CommitEvaluationAtomic persists updated cursor, baseline, pin count,
	// presentation reservation, optional retrieval handle, and actual pending
	// delivery envelopes in ONE transaction, guarded by WHERE state != 'terminal'.
	// Returns ErrSubscriptionTerminal if the row is already terminal in SQLite.
	CommitEvaluationAtomic(ctx context.Context, sub *Subscription, retrieval *RetrievalEntry, pending []DeliveryEnvelope) error
	// CommitPresentation records that presentationID was acknowledged by delivery
	// and deletes it from watch_query_pending_deliveries in ONE transaction.
	CommitPresentation(ctx context.Context, watchID, presentationID string) error
	// CancelAtomic marks watchID terminal, zeroes pins, consumes retrievals, and
	// drops pending deliveries in ONE transaction so restart cannot reactivate it.
	CancelAtomic(ctx context.Context, watchID string, reason TerminalReason) error
	// DeleteSubscription removes a registration on failed registration rollback.
	DeleteSubscription(ctx context.Context, watchID string) error
	// ConsumeRetrievalAtomic marks handle consumed and updates watchID's pinned_count
	// in ONE transaction before disclosing retained rows.
	ConsumeRetrievalAtomic(ctx context.Context, handle, watchID string, newPinnedCount int) error
	// LoadActive loads all non-terminal subscriptions and unconsumed retrievals,
	// failing closed on any malformed durable JSON.
	LoadActive(ctx context.Context) ([]*Subscription, []*RetrievalEntry, error)
	// LoadPendingDeliveries loads all unacknowledged pending deliveries together
	// with their owning subscription, independently of whether a one-shot watch
	// already transitioned to terminal(completed).
	LoadPendingDeliveries(ctx context.Context) ([]PendingDeliveryRecord, error)
	// DrainWakeWork reads and deletes durable wake-work rows atomically.
	DrainWakeWork(ctx context.Context, limit int) ([]db.WakeWorkRow, error)
}

// SQLStore is the SQLite implementation of DurableStore backed by the host DB.
type SQLStore struct {
	db *sql.DB
}

// NewSQLStore wraps an existing *sql.DB containing the watch_query_* and
// watch_wake_work tables.
func NewSQLStore(database *sql.DB) *SQLStore {
	return &SQLStore{db: database}
}

type persistedPositionEntry struct {
	Store    string `json:"store"`
	Table    string `json:"table,omitempty"`
	Revision int64  `json:"revision"`
}

type persistedKeyedEntry struct {
	RowHash   string                `json:"row_hash"`
	KeyValues []sqlshape.ParamValue `json:"key_values,omitempty"`
}

func (s *SQLStore) RegisterAtomic(ctx context.Context, sub *Subscription, applyWM func(tx *sql.Tx) error) error {
	if s == nil || s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if applyWM != nil {
		if err := applyWM(tx); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := insertSubscriptionTx(ctx, tx, sub); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) CommitEvaluationAtomic(ctx context.Context, sub *Subscription, retrieval *RetrievalEntry, pending []DeliveryEnvelope) error {
	if s == nil || s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := updateNonTerminalSubscriptionTx(ctx, tx, sub); err != nil {
		_ = tx.Rollback()
		return err
	}
	if retrieval != nil {
		if err := upsertRetrievalTx(ctx, tx, retrieval); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	for _, env := range pending {
		if err := insertPendingDeliveryTx(ctx, tx, env); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLStore) CommitPresentation(ctx context.Context, watchID, presentationID string) error {
	if s == nil || s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
UPDATE watch_query_subscriptions
SET presentation_committed_id = ?1, updated_at = ?2
WHERE watch_id = ?3`, presentationID, now, watchID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `
DELETE FROM watch_query_pending_deliveries
WHERE presentation_id = ?1`, presentationID); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) CancelAtomic(ctx context.Context, watchID string, reason TerminalReason) error {
	if s == nil || s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
UPDATE watch_query_subscriptions
SET state = 'terminal', terminal_reason = ?1, pinned_count = 0, updated_at = ?2
WHERE watch_id = ?3`, string(reason), now, watchID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE watch_query_retrievals
SET consumed = 1, pinned_count = 0
WHERE watch_id = ?1 AND consumed = 0`, watchID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `
DELETE FROM watch_query_pending_deliveries
WHERE watch_id = ?1`, watchID); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) DeleteSubscription(ctx context.Context, watchID string) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM watch_query_subscriptions WHERE watch_id = ?`, watchID)
	return err
}

func (s *SQLStore) ConsumeRetrievalAtomic(ctx context.Context, handle, watchID string, newPinnedCount int) error {
	if s == nil || s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE watch_query_retrievals
SET consumed = 1, pinned_count = 0
WHERE handle = ?1`, handle); err != nil {
		_ = tx.Rollback()
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
UPDATE watch_query_subscriptions
SET pinned_count = ?1, updated_at = ?2
WHERE watch_id = ?3`, newPinnedCount, now, watchID); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

type serializedSubFields struct {
	paramsJSON, attachedJSON, onJSON, keysJSON string
	posJSON, msJSON, keyedJSON, pendingJSON    string
	countsJSON, expiresAt, normalized, now     string
}

func serializeSubFields(sub *Subscription) (serializedSubFields, error) {
	var f serializedSubFields
	b, err := json.Marshal(sub.Request.Params)
	if err != nil {
		return f, err
	}
	f.paramsJSON = string(b)
	b, err = json.Marshal(sub.Request.Attached)
	if err != nil {
		return f, err
	}
	f.attachedJSON = string(b)
	b, err = json.Marshal(sub.Request.On)
	if err != nil {
		return f, err
	}
	f.onJSON = string(b)
	b, err = json.Marshal(sub.Request.Keys)
	if err != nil {
		return f, err
	}
	f.keysJSON = string(b)

	posList := make([]persistedPositionEntry, 0, len(sub.Position.Entries))
	for k, rev := range sub.Position.Entries {
		posList = append(posList, persistedPositionEntry{Store: k.Store, Table: k.Table, Revision: rev})
	}
	b, err = json.Marshal(posList)
	if err != nil {
		return f, err
	}
	f.posJSON = string(b)

	msMap := make(map[string]int, len(sub.Multiset))
	for h, c := range sub.Multiset {
		msMap[hex.EncodeToString(h[:])] = c
	}
	b, err = json.Marshal(msMap)
	if err != nil {
		return f, err
	}
	f.msJSON = string(b)

	keyedMap := make(map[string]persistedKeyedEntry, len(sub.Keyed))
	for kh, ke := range sub.Keyed {
		keyedMap[hex.EncodeToString(kh[:])] = persistedKeyedEntry{
			RowHash:   hex.EncodeToString(ke.RowHash[:]),
			KeyValues: ke.KeyValues,
		}
	}
	b, err = json.Marshal(keyedMap)
	if err != nil {
		return f, err
	}
	f.keyedJSON = string(b)

	pending := make([]Row, len(sub.PendingOccRows))
	for i, r := range sub.PendingOccRows {
		if r.Persistable {
			pending[i] = r
		} else {
			pending[i] = Row{
				OccurrenceEpoch: r.OccurrenceEpoch,
				OccurrenceSeq:   r.OccurrenceSeq,
				DueInstant:      r.DueInstant,
				Persistable:     false,
			}
		}
	}
	b, err = json.Marshal(pending)
	if err != nil {
		return f, err
	}
	f.pendingJSON = string(b)

	b, err = json.Marshal(sub.Counts)
	if err != nil {
		return f, err
	}
	f.countsJSON = string(b)

	if !sub.ExpiresAt.IsZero() {
		f.expiresAt = sub.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	f.normalized = sub.Request.SQL
	if sub.Analysis != nil && sub.Analysis.NormalizedSQL != "" {
		f.normalized = sub.Analysis.NormalizedSQL
	}
	f.now = time.Now().UTC().Format(time.RFC3339Nano)
	return f, nil
}

func insertSubscriptionTx(ctx context.Context, tx *sql.Tx, sub *Subscription) error {
	f, err := serializeSubFields(sub)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO watch_query_subscriptions (
    watch_id, handle, invocation_id, schedule_class,
    project_id, session_id, owner_id, role, visibility_fingerprint, workspace_id, baseline_id, catalog_version,
    sql_text, normalized_sql, mode, params_json, attached_json, on_json, keys_json, since,
    repeat, expires_at, standing, state, terminal_reason,
    position_json, complete, armed, multiset_json, keyed_json, result_digest,
    occurrence_epoch, examined_through, delivered_through, pending_occ_json,
    consecutive_sql_failures, contention_retry_idx, anchor_time, last_eval_id, last_boot_id,
    pinned_count, retention_counts_json, presentation_reserved_id, presentation_committed_id, updated_at
) VALUES (
    ?1, ?2, ?3, ?4,
    ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12,
    ?13, ?14, ?15, ?16, ?17, ?18, ?19, ?20,
    ?21, ?22, ?23, ?24, ?25,
    ?26, ?27, ?28, ?29, ?30, ?31,
    ?32, ?33, ?34, ?35,
    ?36, ?37, ?38, ?39, ?40,
    ?41, ?42, ?43, ?44, ?45
)`,
		sub.WatchID, sub.Handle, sub.InvocationID, string(sub.Class),
		sub.Route.ProjectID, sub.Route.SessionID, sub.Route.OwnerID, sub.Route.Role, sub.Route.VisibilityFingerprint, sub.Route.WorkspaceID, sub.Route.BaselineID, sub.CatalogVersion,
		sub.Request.SQL, f.normalized, string(sub.Request.Mode), f.paramsJSON, f.attachedJSON, f.onJSON, f.keysJSON, string(sub.Request.Since),
		boolToInt(sub.Repeat), f.expiresAt, boolToInt(sub.Standing), string(sub.State), string(sub.Terminal),
		f.posJSON, boolToInt(sub.Complete), boolToInt(sub.Armed), f.msJSON, f.keyedJSON, hex.EncodeToString(sub.ResultDigest[:]),
		sub.OccurrenceEpoch, sub.ExaminedThrough, sub.DeliveredThrough, f.pendingJSON,
		sub.ConsecutiveSQLFailures, sub.ContentionRetryIdx, sub.AnchorTime.UTC().Format(time.RFC3339Nano), sub.LastEvalID, sub.LastBootID,
		sub.PinnedCount, f.countsJSON, sub.PresentationReservedID, sub.PresentationCommittedID, f.now,
	)
	return err
}

// updateNonTerminalSubscriptionTx guards against stale evaluations overwriting
// a durable cancellation or termination in SQLite (WHERE state != 'terminal').
func updateNonTerminalSubscriptionTx(ctx context.Context, tx *sql.Tx, sub *Subscription) error {
	f, err := serializeSubFields(sub)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
UPDATE watch_query_subscriptions SET
    visibility_fingerprint = ?1,
    catalog_version = ?2,
    state = ?3,
    terminal_reason = ?4,
    position_json = ?5,
    complete = ?6,
    armed = ?7,
    multiset_json = ?8,
    keyed_json = ?9,
    result_digest = ?10,
    occurrence_epoch = ?11,
    examined_through = ?12,
    delivered_through = ?13,
    pending_occ_json = ?14,
    consecutive_sql_failures = ?15,
    contention_retry_idx = ?16,
    anchor_time = ?17,
    last_eval_id = ?18,
    last_boot_id = ?19,
    pinned_count = ?20,
    retention_counts_json = ?21,
    presentation_reserved_id = ?22,
    presentation_committed_id = ?23,
    updated_at = ?24
WHERE watch_id = ?25 AND state != 'terminal'`,
		sub.Route.VisibilityFingerprint, sub.CatalogVersion, string(sub.State), string(sub.Terminal),
		f.posJSON, boolToInt(sub.Complete), boolToInt(sub.Armed), f.msJSON, f.keyedJSON, hex.EncodeToString(sub.ResultDigest[:]),
		sub.OccurrenceEpoch, sub.ExaminedThrough, sub.DeliveredThrough, f.pendingJSON,
		sub.ConsecutiveSQLFailures, sub.ContentionRetryIdx, sub.AnchorTime.UTC().Format(time.RFC3339Nano), sub.LastEvalID, sub.LastBootID,
		sub.PinnedCount, f.countsJSON, sub.PresentationReservedID, sub.PresentationCommittedID, f.now,
		sub.WatchID,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrSubscriptionTerminal
	}
	return nil
}

func insertPendingDeliveryTx(ctx context.Context, tx *sql.Tx, env DeliveryEnvelope) error {
	if env.PresentationID == "" {
		return nil
	}
	// Strip non-persistable row values so non-persistable content never enters SQLite.
	sanitized := env
	if len(env.Rows) > 0 {
		sanitized.Rows = make([]Row, len(env.Rows))
		for i, r := range env.Rows {
			if r.Persistable {
				sanitized.Rows[i] = r
			} else {
				sanitized.Rows[i] = Row{
					Untrusted:       r.Untrusted,
					Persistable:     false,
					OccurrenceEpoch: r.OccurrenceEpoch,
					OccurrenceSeq:   r.OccurrenceSeq,
					DueInstant:      r.DueInstant,
				}
			}
		}
	}
	b, err := json.Marshal(sanitized)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = tx.ExecContext(ctx, `
INSERT INTO watch_query_pending_deliveries (presentation_id, watch_id, envelope_json, created_at)
VALUES (?1, ?2, ?3, ?4)
ON CONFLICT(presentation_id) DO NOTHING`,
		env.PresentationID, env.WatchID, string(b), now)
	return err
}

func upsertRetrievalTx(ctx context.Context, tx *sql.Tx, entry *RetrievalEntry) error {
	rowsJSON := "[]"
	if entry.Persistable && len(entry.Rows) > 0 {
		b, err := json.Marshal(entry.Rows)
		if err != nil {
			return err
		}
		rowsJSON = string(b)
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO watch_query_retrievals (
    handle, watch_id, project_id, session_id, owner_id, role, visibility_fingerprint,
    persistable, boot_id, rows_json, pinned_count, expires_at, consumed
) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13)
ON CONFLICT(handle) DO UPDATE SET
    consumed = excluded.consumed,
    pinned_count = excluded.pinned_count`,
		entry.Handle, entry.WatchID, entry.ProjectID, entry.SessionID, entry.OwnerID, entry.Role, entry.VisibilityFingerprint,
		boolToInt(entry.Persistable), entry.BootID, rowsJSON, entry.PinnedCount, entry.ExpiresAt.UTC().Format(time.RFC3339Nano), boolToInt(entry.Consumed),
	)
	return err
}

func (s *SQLStore) LoadActive(ctx context.Context) ([]*Subscription, []*RetrievalEntry, error) {
	if s == nil || s.db == nil {
		return nil, nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT watch_id, handle, invocation_id, schedule_class,
       project_id, session_id, owner_id, role, visibility_fingerprint, workspace_id, baseline_id, catalog_version,
       sql_text, mode, params_json, attached_json, on_json, keys_json, since,
       repeat, expires_at, standing, state, terminal_reason,
       position_json, complete, armed, multiset_json, keyed_json, result_digest,
       occurrence_epoch, examined_through, delivered_through, pending_occ_json,
       consecutive_sql_failures, contention_retry_idx, anchor_time, last_eval_id, last_boot_id,
       pinned_count, retention_counts_json, presentation_reserved_id, presentation_committed_id
FROM watch_query_subscriptions
WHERE state != 'terminal'`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	var subs []*Subscription
	for rows.Next() {
		sub, err := scanSubscriptionRow(rows)
		if err != nil {
			return nil, nil, err
		}
		subs = append(subs, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rRows, err := s.db.QueryContext(ctx, `
SELECT handle, watch_id, project_id, session_id, owner_id, role, visibility_fingerprint,
       persistable, boot_id, rows_json, pinned_count, expires_at, consumed
FROM watch_query_retrievals
WHERE consumed = 0`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rRows.Close() }()

	var retrievals []*RetrievalEntry
	for rRows.Next() {
		var e RetrievalEntry
		var persistInt, consumedInt int
		var rowsRaw, expRaw string
		if err := rRows.Scan(
			&e.Handle, &e.WatchID, &e.ProjectID, &e.SessionID, &e.OwnerID, &e.Role, &e.VisibilityFingerprint,
			&persistInt, &e.BootID, &rowsRaw, &e.PinnedCount, &expRaw, &consumedInt,
		); err != nil {
			return nil, nil, err
		}
		e.Persistable = persistInt != 0
		e.Consumed = consumedInt != 0
		exp, err := time.Parse(time.RFC3339Nano, expRaw)
		if err != nil {
			return nil, nil, fmt.Errorf("malformed retrieval expires_at for %s: %w", e.Handle, err)
		}
		e.ExpiresAt = exp.UTC()
		if e.Persistable && rowsRaw != "" && rowsRaw != "[]" {
			if err := json.Unmarshal([]byte(rowsRaw), &e.Rows); err != nil {
				return nil, nil, fmt.Errorf("malformed retrieval rows_json for %s: %w", e.Handle, err)
			}
		}
		retrievals = append(retrievals, &e)
	}
	return subs, retrievals, rRows.Err()
}

func (s *SQLStore) LoadPendingDeliveries(ctx context.Context) ([]PendingDeliveryRecord, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT s.watch_id, s.handle, s.invocation_id, s.schedule_class,
       s.project_id, s.session_id, s.owner_id, s.role, s.visibility_fingerprint, s.workspace_id, s.baseline_id, s.catalog_version,
       s.sql_text, s.mode, s.params_json, s.attached_json, s.on_json, s.keys_json, s.since,
       s.repeat, s.expires_at, s.standing, s.state, s.terminal_reason,
       s.position_json, s.complete, s.armed, s.multiset_json, s.keyed_json, s.result_digest,
       s.occurrence_epoch, s.examined_through, s.delivered_through, s.pending_occ_json,
       s.consecutive_sql_failures, s.contention_retry_idx, s.anchor_time, s.last_eval_id, s.last_boot_id,
       s.pinned_count, s.retention_counts_json, s.presentation_reserved_id, s.presentation_committed_id,
       p.envelope_json
FROM watch_query_pending_deliveries p
JOIN watch_query_subscriptions s ON s.watch_id = p.watch_id
WHERE s.terminal_reason NOT IN ('canceled', 'authority_lost', 'relation_removed')
ORDER BY p.created_at ASC, p.presentation_id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []PendingDeliveryRecord
	for rows.Next() {
		sub, envRaw, err := scanSubscriptionWithEnvelopeRow(rows)
		if err != nil {
			return nil, err
		}
		var env DeliveryEnvelope
		if err := json.Unmarshal([]byte(envRaw), &env); err != nil {
			return nil, fmt.Errorf("malformed pending delivery envelope for %s: %w", sub.WatchID, err)
		}
		out = append(out, PendingDeliveryRecord{Subscription: sub, Envelope: env})
	}
	return out, rows.Err()
}

func (s *SQLStore) DrainWakeWork(ctx context.Context, limit int) ([]db.WakeWorkRow, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	rows, err := db.DrainWakeWork(ctx, tx, limit)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return rows, nil
}

func scanSubscriptionRow(rows *sql.Rows) (*Subscription, error) {
	sub, _, err := scanSubscriptionInternal(rows, false)
	return sub, err
}

func scanSubscriptionWithEnvelopeRow(rows *sql.Rows) (*Subscription, string, error) {
	return scanSubscriptionInternal(rows, true)
}

func scanSubscriptionInternal(rows *sql.Rows, withEnvelope bool) (*Subscription, string, error) {
	sub := &Subscription{Position: NewPositionVector(), Multiset: RowMultiset{}, Keyed: KeyedMap{}}
	var classStr, modeStr, sinceStr, stateStr, termStr string
	var paramsRaw, attachedRaw, onRaw, keysRaw, posRaw, msRaw, keyedRaw, digestHex, pendingRaw, countsRaw string
	var repeatInt, standingInt, completeInt, armedInt int
	var expiresRaw, anchorRaw, envRaw string
	dest := []any{
		&sub.WatchID, &sub.Handle, &sub.InvocationID, &classStr,
		&sub.Route.ProjectID, &sub.Route.SessionID, &sub.Route.OwnerID, &sub.Route.Role, &sub.Route.VisibilityFingerprint, &sub.Route.WorkspaceID, &sub.Route.BaselineID, &sub.CatalogVersion,
		&sub.Request.SQL, &modeStr, &paramsRaw, &attachedRaw, &onRaw, &keysRaw, &sinceStr,
		&repeatInt, &expiresRaw, &standingInt, &stateStr, &termStr,
		&posRaw, &completeInt, &armedInt, &msRaw, &keyedRaw, &digestHex,
		&sub.OccurrenceEpoch, &sub.ExaminedThrough, &sub.DeliveredThrough, &pendingRaw,
		&sub.ConsecutiveSQLFailures, &sub.ContentionRetryIdx, &anchorRaw, &sub.LastEvalID, &sub.LastBootID,
		&sub.PinnedCount, &countsRaw, &sub.PresentationReservedID, &sub.PresentationCommittedID,
	}
	if withEnvelope {
		dest = append(dest, &envRaw)
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, "", fmt.Errorf("scan subscription: %w", err)
	}
	sub.Class = ScheduleClass(classStr)
	sub.Request.Mode = sqlshape.Mode(modeStr)
	sub.Request.Since = sqlshape.Since(sinceStr)
	sub.Repeat = repeatInt != 0
	sub.Standing = standingInt != 0
	sub.State = SubscriptionState(stateStr)
	sub.Terminal = TerminalReason(termStr)
	sub.Complete = completeInt != 0
	sub.Armed = armedInt != 0
	sub.Route.CatalogVersion = sub.CatalogVersion

	if err := json.Unmarshal([]byte(paramsRaw), &sub.Request.Params); err != nil {
		return nil, "", fmt.Errorf("malformed params_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(attachedRaw), &sub.Request.Attached); err != nil {
		return nil, "", fmt.Errorf("malformed attached_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(onRaw), &sub.Request.On); err != nil {
		return nil, "", fmt.Errorf("malformed on_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(keysRaw), &sub.Request.Keys); err != nil {
		return nil, "", fmt.Errorf("malformed keys_json for %s: %w", sub.WatchID, err)
	}
	if expiresRaw != "" {
		t, err := time.Parse(time.RFC3339Nano, expiresRaw)
		if err != nil {
			return nil, "", fmt.Errorf("malformed expires_at for %s: %w", sub.WatchID, err)
		}
		sub.ExpiresAt = t.UTC()
	}
	anchor, err := time.Parse(time.RFC3339Nano, anchorRaw)
	if err != nil {
		return nil, "", fmt.Errorf("malformed anchor_time for %s: %w", sub.WatchID, err)
	}
	sub.AnchorTime = anchor.UTC()

	var posList []persistedPositionEntry
	if err := json.Unmarshal([]byte(posRaw), &posList); err != nil {
		return nil, "", fmt.Errorf("malformed position_json for %s: %w", sub.WatchID, err)
	}
	for _, pe := range posList {
		sub.Position.Entries[StoreKey{Store: pe.Store, Table: pe.Table}] = pe.Revision
	}
	var msMap map[string]int
	if err := json.Unmarshal([]byte(msRaw), &msMap); err != nil {
		return nil, "", fmt.Errorf("malformed multiset_json for %s: %w", sub.WatchID, err)
	}
	for kHex, c := range msMap {
		b, err := hex.DecodeString(kHex)
		if err != nil || len(b) != 32 {
			return nil, "", fmt.Errorf("malformed multiset hash for %s", sub.WatchID)
		}
		var h [32]byte
		copy(h[:], b)
		sub.Multiset[h] = c
	}
	var keyedMap map[string]persistedKeyedEntry
	if err := json.Unmarshal([]byte(keyedRaw), &keyedMap); err != nil {
		return nil, "", fmt.Errorf("malformed keyed_json for %s: %w", sub.WatchID, err)
	}
	for kHex, ke := range keyedMap {
		kb, err1 := hex.DecodeString(kHex)
		rb, err2 := hex.DecodeString(ke.RowHash)
		if err1 != nil || err2 != nil || len(kb) != 32 || len(rb) != 32 {
			return nil, "", fmt.Errorf("malformed keyed hash for %s", sub.WatchID)
		}
		var kh, rh [32]byte
		copy(kh[:], kb)
		copy(rh[:], rb)
		sub.Keyed[kh] = KeyedEntry{RowHash: rh, KeyValues: ke.KeyValues}
	}
	if digestHex != "" {
		b, err := hex.DecodeString(digestHex)
		if err != nil || len(b) != 32 {
			return nil, "", fmt.Errorf("malformed result_digest for %s", sub.WatchID)
		}
		copy(sub.ResultDigest[:], b)
	}
	if err := json.Unmarshal([]byte(pendingRaw), &sub.PendingOccRows); err != nil {
		return nil, "", fmt.Errorf("malformed pending_occ_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(countsRaw), &sub.Counts); err != nil {
		return nil, "", fmt.Errorf("malformed retention_counts_json for %s: %w", sub.WatchID, err)
	}
	return sub, envRaw, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
