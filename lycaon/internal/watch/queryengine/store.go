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
)

// ErrSubscriptionTerminal is returned by CommitEvaluationAtomic when the
// durable subscription row is already terminal (e.g. concurrently canceled),
// preventing a stale evaluation from overwriting durable cancellation.
var ErrSubscriptionTerminal = errors.New("subscription is already terminal in durable store")

// PendingDeliveryRecord binds a persisted DeliveryEnvelope to its owning
// subscription (which may already be terminal for a completed one-shot or an
// owed terminal notice).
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
	// CommitPresentation records that the engine is done with presentationID and
	// drops its delivery unless it was offered to its reader, in ONE transaction.
	CommitPresentation(ctx context.Context, watchID, presentationID string) error
	// CancelAtomic marks watchID terminal, zeroes pins, consumes retrievals, and
	// drops pending deliveries in ONE transaction so restart cannot reactivate it.
	CancelAtomic(ctx context.Context, watchID string, reason TerminalReason) error
	// CancelWithNoticeAtomic marks watchID terminal, zeroes pins, consumes
	// retrievals, drops stale non-terminal pending deliveries, and durably
	// persists the owed terminal notice in ONE transaction.
	CancelWithNoticeAtomic(ctx context.Context, watchID string, reason TerminalReason, notice *DeliveryEnvelope) error
	// UpdateControlAtomic durably updates subscription state (paused/armed) and
	// delivery_mode (collect/wake) for a non-terminal watch.
	UpdateControlAtomic(ctx context.Context, watchID string, state SubscriptionState, deliveryMode string) error
	// DeleteSubscription removes a registration on failed registration rollback.
	DeleteSubscription(ctx context.Context, watchID string) error
	// ConsumeRetrievalAtomic marks handle consumed and updates watchID's pinned_count
	// in ONE transaction before disclosing retained rows.
	ConsumeRetrievalAtomic(ctx context.Context, handle, watchID string, newPinnedCount int) error
	// LoadActive loads all non-terminal subscriptions, completed one-shot owners
	// that still hold unconsumed retrievals, and all unconsumed retrievals,
	// failing closed on any malformed durable JSON.
	LoadActive(ctx context.Context) ([]*Subscription, []*RetrievalEntry, error)
	// LoadPendingDeliveries loads all unacknowledged pending deliveries together
	// with their owning subscription, independently of whether a one-shot watch
	// already transitioned to terminal(completed) or terminal(owed notice).
	LoadPendingDeliveries(ctx context.Context) ([]PendingDeliveryRecord, error)
	// DrainWakeWork reads and deletes durable wake-work rows atomically.
	DrainWakeWork(ctx context.Context, limit int) ([]db.WakeWorkRow, error)
}

// SQLStore is the SQLite implementation of DurableStore backed by the host DB.
type SQLStore struct {
	db       db.Handle
	retained RetainedBodyStore
}

// NewSQLStore wraps an existing db.Handle (*sql.DB or *db.Store) containing the
// watch_query_* and watch_wake_work tables, using a default SQLRetainedBodyStore
// backed by watch_query_retained_bodies so raw row JSON never enters delivery/retrieval tables.
func NewSQLStore(database db.Handle) *SQLStore {
	return &SQLStore{db: database, retained: NewSQLRetainedBodyStore(database, nil, nil)}
}

// NewSQLStoreWithRetained wraps database and routes persistable delivery and
// retrieval row bodies through retained (with screening and lifetime). Passing
// nil retained causes persisting persistable rows to fail with ErrRetainedStoreRequired.
func NewSQLStoreWithRetained(database db.Handle, retained RetainedBodyStore) *SQLStore {
	return &SQLStore{db: database, retained: retained}
}

// Retained returns the configured RetainedBodyStore for this SQLStore.
func (s *SQLStore) Retained() RetainedBodyStore {
	if s == nil {
		return nil
	}
	return s.retained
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
	// Prepare persistable row bodies through RetainedBodyStore (when wired)
	// before opening the SQLite write transaction so screening/storage cannot
	// fail mid-commit or bypass the retained-result store.
	preparedPending := make([]DeliveryEnvelope, len(pending))
	for i, env := range pending {
		prep, err := prepareEnvelopeForPersistence(ctx, env, s.retained, sub.ExpiresAt)
		if err != nil {
			return err
		}
		preparedPending[i] = prep
	}
	var retCopy *RetrievalEntry
	if retrieval != nil {
		cp := *retrieval
		if cp.Persistable && len(cp.Rows) > 0 {
			if s.retained == nil {
				return ErrRetainedStoreRequired
			}
			refHandle, err := s.retained.StoreRetainedRows(ctx, cp.WatchID, cp.Handle, cp.Rows, cp.ExpiresAt)
			if err != nil {
				return err
			}
			cp.RetainedBodyHandle = refHandle
			cp.Rows = nil
		}
		retCopy = &cp
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := updateNonTerminalSubscriptionTx(ctx, tx, sub); err != nil {
		_ = tx.Rollback()
		return err
	}
	if retCopy != nil {
		if err := upsertRetrievalTx(ctx, tx, retCopy); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	for _, env := range preparedPending {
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
DELETE FROM watch_query_deliveries
WHERE presentation_id = ?1 AND offered_at IS NULL`, presentationID); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) CancelAtomic(ctx context.Context, watchID string, reason TerminalReason) error {
	return s.CancelWithNoticeAtomic(ctx, watchID, reason, nil)
}

func (s *SQLStore) CancelWithNoticeAtomic(ctx context.Context, watchID string, reason TerminalReason, notice *DeliveryEnvelope) error {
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
DELETE FROM watch_query_deliveries
WHERE watch_id = ?1 AND offered_at IS NULL`, watchID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if notice != nil {
		if err := insertPendingDeliveryTx(ctx, tx, *notice); err != nil {
			_ = tx.Rollback()
			return err
		}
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

func (s *SQLStore) UpdateControlAtomic(ctx context.Context, watchID string, state SubscriptionState, deliveryMode string) error {
	if s == nil || s.db == nil {
		return nil
	}
	if deliveryMode == "" {
		deliveryMode = "wake"
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.db.ExecContext(ctx, `
UPDATE watch_query_subscriptions
SET state = ?1, delivery_mode = ?2, updated_at = ?3
WHERE watch_id = ?4 AND state != 'terminal'`, string(state), deliveryMode, now, watchID)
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

func (s *SQLStore) LoadActive(ctx context.Context) ([]*Subscription, []*RetrievalEntry, error) {
	if s == nil || s.db == nil {
		return nil, nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT watch_id, handle, invocation_id, schedule_class,
       project_id, session_id, owner_id, role, visibility_fingerprint, workspace_id, baseline_id, included_results_json, catalog_version,
       sql_text, database_operand, mode, params_json, attached_json, on_json, keys_json, since,
       repeat, delivery_mode, expires_at, standing, state, terminal_reason,
       position_json, complete, armed, multiset_json, keyed_json, result_digest,
       occurrence_epoch, examined_through, delivered_through, pending_occ_json,
       consecutive_sql_failures, contention_retry_idx, anchor_time, last_eval_id, last_boot_id,
       pinned_count, retention_counts_json, presentation_reserved_id, presentation_committed_id, saved_objects_json
FROM watch_query_subscriptions
WHERE state != 'terminal'
   OR (terminal_reason = 'completed' AND EXISTS (
       SELECT 1 FROM watch_query_retrievals r
       WHERE r.watch_id = watch_query_subscriptions.watch_id AND r.consumed = 0
   ))`)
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
			var refEnvelope struct {
				RetainedBodyHandle string `json:"retained_body_handle"`
			}
			if err := json.Unmarshal([]byte(rowsRaw), &refEnvelope); err != nil || refEnvelope.RetainedBodyHandle == "" {
				return nil, nil, fmt.Errorf("malformed retrieval retained handle for %s", e.Handle)
			}
			e.RetainedBodyHandle = refEnvelope.RetainedBodyHandle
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
       s.project_id, s.session_id, s.owner_id, s.role, s.visibility_fingerprint, s.workspace_id, s.baseline_id, s.included_results_json, s.catalog_version,
       s.sql_text, s.database_operand, s.mode, s.params_json, s.attached_json, s.on_json, s.keys_json, s.since,
       s.repeat, s.delivery_mode, s.expires_at, s.standing, s.state, s.terminal_reason,
       s.position_json, s.complete, s.armed, s.multiset_json, s.keyed_json, s.result_digest,
       s.occurrence_epoch, s.examined_through, s.delivered_through, s.pending_occ_json,
       s.consecutive_sql_failures, s.contention_retry_idx, s.anchor_time, s.last_eval_id, s.last_boot_id,
       s.pinned_count, s.retention_counts_json, s.presentation_reserved_id, s.presentation_committed_id, s.saved_objects_json,
       p.envelope_json
FROM watch_query_deliveries p
JOIN watch_query_subscriptions s ON s.watch_id = p.watch_id
WHERE p.offered_at IS NULL AND s.terminal_reason != 'canceled'
ORDER BY p.id`)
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

func insertSubscriptionTx(ctx context.Context, tx *sql.Tx, sub *Subscription) error {
	f, err := serializeSubFields(sub)
	if err != nil {
		return err
	}
	deliveryMode := sub.DeliveryMode
	if deliveryMode == "" {
		deliveryMode = "wake"
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO watch_query_subscriptions (
    watch_id, handle, invocation_id, schedule_class,
    project_id, session_id, owner_id, role, visibility_fingerprint, workspace_id, baseline_id, included_results_json, catalog_version,
    sql_text, normalized_sql, database_operand, mode, params_json, attached_json, on_json, keys_json, since,
    repeat, delivery_mode, expires_at, standing, state, terminal_reason,
    position_json, complete, armed, multiset_json, keyed_json, result_digest,
    occurrence_epoch, examined_through, delivered_through, pending_occ_json,
    consecutive_sql_failures, contention_retry_idx, anchor_time, last_eval_id, last_boot_id,
    pinned_count, retention_counts_json, presentation_reserved_id, presentation_committed_id, updated_at, saved_objects_json
) VALUES (
    ?1, ?2, ?3, ?4,
    ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13,
    ?14, ?15, ?16, ?17, ?18, ?19, ?20, ?21, ?22,
    ?23, ?24, ?25, ?26, ?27, ?28,
    ?29, ?30, ?31, ?32, ?33, ?34,
    ?35, ?36, ?37, ?38,
    ?39, ?40, ?41, ?42, ?43,
    ?44, ?45, ?46, ?47, ?48, ?49
)`,
		sub.WatchID, sub.Handle, sub.InvocationID, string(sub.Class),
		sub.Route.ProjectID, sub.Route.SessionID, sub.Route.OwnerID, sub.Route.Role, sub.Route.VisibilityFingerprint, sub.Route.WorkspaceID, sub.Route.BaselineID, f.includedResultsJSON, sub.CatalogVersion,
		sub.Request.SQL, f.normalized, sub.Request.Database, string(sub.Request.Mode), f.paramsJSON, f.attachedJSON, f.onJSON, f.keysJSON, string(sub.Request.Since),
		boolToInt(sub.Repeat), deliveryMode, f.expiresAt, boolToInt(sub.Standing), string(sub.State), string(sub.Terminal),
		f.posJSON, boolToInt(sub.Complete), boolToInt(sub.Armed), f.msJSON, f.keyedJSON, hex.EncodeToString(sub.ResultDigest[:]),
		sub.OccurrenceEpoch, sub.ExaminedThrough, sub.DeliveredThrough, f.pendingJSON,
		sub.ConsecutiveSQLFailures, sub.ContentionRetryIdx, sub.AnchorTime.UTC().Format(time.RFC3339Nano), sub.LastEvalID, sub.LastBootID,
		sub.PinnedCount, f.countsJSON, sub.PresentationReservedID, sub.PresentationCommittedID, f.now, f.savedJSON,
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
    workspace_id = ?2,
    baseline_id = ?3,
    included_results_json = ?4,
    catalog_version = ?5,
    state = ?6,
    terminal_reason = ?7,
    position_json = ?8,
    complete = ?9,
    armed = ?10,
    multiset_json = ?11,
    keyed_json = ?12,
    result_digest = ?13,
    occurrence_epoch = ?14,
    examined_through = ?15,
    delivered_through = ?16,
    pending_occ_json = ?17,
    consecutive_sql_failures = ?18,
    contention_retry_idx = ?19,
    anchor_time = ?20,
    last_eval_id = ?21,
    last_boot_id = ?22,
    pinned_count = ?23,
    retention_counts_json = ?24,
    presentation_reserved_id = ?25,
    presentation_committed_id = ?26,
    updated_at = ?27
WHERE watch_id = ?28 AND state != 'terminal'`,
		sub.Route.VisibilityFingerprint, sub.Route.WorkspaceID, sub.Route.BaselineID, f.includedResultsJSON, sub.CatalogVersion, string(sub.State), string(sub.Terminal),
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
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err = tx.ExecContext(ctx, `
INSERT INTO watch_query_deliveries (
    presentation_id, watch_id, handle, session_id, owner_id, visibility_fingerprint, envelope_json, created_at
) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)
ON CONFLICT(presentation_id) DO NOTHING`,
		env.PresentationID, env.WatchID, env.Handle, env.RecipientSessionID, env.RecipientOwnerID, env.VisibilityFingerprint, string(b), now)
	return err
}

func upsertRetrievalTx(ctx context.Context, tx *sql.Tx, entry *RetrievalEntry) error {
	rowsJSON := "[]"
	if entry.Persistable && entry.RetainedBodyHandle != "" {
		b, err := json.Marshal(struct {
			RetainedBodyHandle string `json:"retained_body_handle"`
		}{RetainedBodyHandle: entry.RetainedBodyHandle})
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
