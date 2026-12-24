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
	"github.com/lycaon/lycaon/internal/watch"
)

// ErrSubscriptionTerminal is returned for a subscription that has ended in the
// store, so that a late write cannot bring it back.
var ErrSubscriptionTerminal = errors.New("subscription is already terminal in durable store")

// endedError is ErrSubscriptionTerminal with the reason the store holds.
type endedError struct{ reason TerminalReason }

func (e *endedError) Error() string { return ErrSubscriptionTerminal.Error() + ": " + string(e.reason) }
func (e *endedError) Unwrap() error { return ErrSubscriptionTerminal }

// notLiveError says why a write that needs a live subscription changed no row.
func notLiveError(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, watchID string) error {
	var reason string
	err := q.QueryRowContext(ctx, `SELECT terminal_reason FROM watch_query_subscriptions WHERE watch_id = ?1`, watchID).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSubscriptionGone
	}
	if err != nil {
		return err
	}
	return &endedError{reason: TerminalReason(reason)}
}

// ErrSubscriptionGone is returned for a subscription whose row was deleted with
// its session.
var ErrSubscriptionGone = errors.New("subscription was deleted with its session")

// DurableStore persists query subscription state and pending deliveries in
// SQLite using single-transaction owner operations so a fresh Engine recovers
// cleanly across restarts.
type DurableStore interface {
	// RegisterAtomic reads the watermark (inside tx so retention cannot interleave),
	// applies it to sub via applyWM, and inserts the subscription in ONE atomic
	// transaction.
	RegisterAtomic(ctx context.Context, sub *Subscription, applyWM func(tx *sql.Tx) error) error
	// CommitEvaluationAtomic persists the updated cursor, baseline and pending
	// delivery envelopes in ONE transaction, guarded by WHERE state != 'terminal'.
	// Returns ErrSubscriptionTerminal if the row has ended, and
	// ErrSubscriptionGone if it was deleted.
	CommitEvaluationAtomic(ctx context.Context, sub *Subscription, pending []DeliveryEnvelope) error
	// CommitPresentation drops the delivery of presentationID, which the engine is
	// done with, unless it was offered to its reader.
	CommitPresentation(ctx context.Context, presentationID string) error
	// CancelAtomic marks watchID terminal in ONE transaction so a restart cannot
	// reactivate it.
	CancelAtomic(ctx context.Context, watchID string, reason TerminalReason) error
	// CancelWithNoticeAtomic marks watchID terminal, withdraws the deliveries that
	// its reason takes back, and durably persists the owed terminal notice in ONE
	// transaction. The working state of the evaluation goes with it. Returns
	// ErrSubscriptionGone, and stores no notice, when the row was deleted.
	CancelWithNoticeAtomic(ctx context.Context, watchID string, reason TerminalReason, notice *DeliveryEnvelope) error
	// EndSessionsTx ends the live subscriptions of sessionIDs inside tx, each with
	// the notice that it owes. Fires that were not offered yet stay owed.
	EndSessionsTx(ctx context.Context, tx *sql.Tx, sessionIDs []string, reason TerminalReason, notice func(*Subscription) DeliveryEnvelope) error
	// UpdateControlAtomic durably updates subscription state (paused/armed) and
	// delivery_mode (collect/wake) for a non-terminal watch.
	UpdateControlAtomic(ctx context.Context, watchID string, state SubscriptionState, deliveryMode string) error
	// DeleteSubscription removes a registration on failed registration rollback.
	DeleteSubscription(ctx context.Context, watchID string) error
	// LoadSubscriptions loads the live subscriptions and those that ended with a
	// delivery no message has shown, failing closed on malformed durable JSON.
	LoadSubscriptions(ctx context.Context) ([]*Subscription, error)
	// LoadPendingDeliveries loads the deliveries that were never offered.
	LoadPendingDeliveries(ctx context.Context) ([]DeliveryEnvelope, error)
	// Retained keeps the rows of deliveries.
	Retained() RetainedBodyStore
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
// backed by watch_query_retained_bodies so raw row JSON never enters the delivery table.
func NewSQLStore(database db.Handle) *SQLStore {
	return &SQLStore{db: database, retained: NewSQLRetainedBodyStore(database, nil, nil)}
}

// NewSQLStoreWithRetained wraps database and routes persistable delivery row
// bodies through retained (with screening and lifetime). Passing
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
	stopped, err := watch.SessionStoppedTx(ctx, tx, sub.Route.SessionID)
	if err == nil && stopped {
		err = watch.ErrSessionStopped
	}
	if err == nil && applyWM != nil {
		err = applyWM(tx)
	}
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := insertSubscriptionTx(ctx, tx, sub); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) CommitEvaluationAtomic(ctx context.Context, sub *Subscription, pending []DeliveryEnvelope) error {
	if s == nil || s.db == nil {
		return nil
	}
	// Prepare persistable row bodies through RetainedBodyStore (when wired)
	// before opening the SQLite write transaction so screening/storage cannot
	// fail mid-commit or bypass the retained-result store.
	preparedPending := make([]DeliveryEnvelope, len(pending))
	for i, env := range pending {
		prep, err := prepareEnvelopeForPersistence(ctx, env, s.retained)
		if err != nil {
			return err
		}
		preparedPending[i] = prep
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := updateNonTerminalSubscriptionTx(ctx, tx, sub); err != nil {
		_ = tx.Rollback()
		return err
	}
	for _, env := range preparedPending {
		if err := insertPendingDeliveryTx(ctx, tx, env); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLStore) CommitPresentation(ctx context.Context, presentationID string) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
DELETE FROM watch_query_deliveries
WHERE presentation_id = ?1 AND offered_at IS NULL`, presentationID)
	return err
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
	if err := endSubscriptionTx(ctx, tx, watchID, reason, notice); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) EndSessionsTx(ctx context.Context, tx *sql.Tx, sessionIDs []string, reason TerminalReason, notice func(*Subscription) DeliveryEnvelope) error {
	if s == nil || s.db == nil {
		return nil
	}
	for _, sessionID := range sessionIDs {
		subs, err := querySubscriptions(ctx, tx, `s.session_id = ?1 AND s.state != 'terminal'`, sessionID)
		if err != nil {
			return err
		}
		for _, sub := range subs {
			owed := notice(sub)
			if err := endSubscriptionTx(ctx, tx, sub.WatchID, reason, &owed); err != nil {
				return err
			}
		}
	}
	return nil
}

func endSubscriptionTx(ctx context.Context, tx *sql.Tx, watchID string, reason TerminalReason, notice *DeliveryEnvelope) error {
	res, err := tx.ExecContext(ctx, `
UPDATE watch_query_subscriptions
SET state = 'terminal', terminal_reason = ?1, updated_at = ?2,
    position_json = '[]', multiset_json = '{}', keyed_json = '{}', pending_occ_json = '[]'
WHERE watch_id = ?3 AND state != 'terminal'`, string(reason), time.Now().UTC().Format(time.RFC3339Nano), watchID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return notLiveError(ctx, tx, watchID)
	}
	if reason.withdrawsFires() {
		if _, err := tx.ExecContext(ctx, `
DELETE FROM watch_query_deliveries
WHERE watch_id = ?1 AND offered_at IS NULL`, watchID); err != nil {
			return err
		}
	}
	if notice == nil {
		return nil
	}
	return insertPendingDeliveryTx(ctx, tx, *notice)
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
		return notLiveError(ctx, s.db, watchID)
	}
	return nil
}

func (s *SQLStore) LoadSubscriptions(ctx context.Context) ([]*Subscription, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	return querySubscriptions(ctx, s.db, `s.state != 'terminal'
   OR EXISTS (SELECT 1 FROM watch_query_deliveries d WHERE d.watch_id = s.watch_id AND d.shown_at IS NULL)`)
}

func querySubscriptions(ctx context.Context, q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, where string, args ...any) ([]*Subscription, error) {
	rows, err := q.QueryContext(ctx, `
SELECT watch_id, handle, invocation_id,
       project_id, session_id, owner_id, role, visibility_fingerprint, workspace_id, baseline_id, included_results_json, catalog_version,
       sql_text, database_operand, mode, params_json, attached_json, on_json, keys_json, since,
       repeat, delivery_mode, expires_at, standing, state, terminal_reason,
       position_json, complete, armed, multiset_json, keyed_json, result_digest,
       occurrence_epoch, examined_through, delivered_through, pending_occ_json,
       consecutive_sql_failures, contention_retry_idx, anchor_time, last_eval_id, last_boot_id
FROM watch_query_subscriptions s
WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var subs []*Subscription
	for rows.Next() {
		sub, err := scanSubscriptionRow(rows)
		if err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

func (s *SQLStore) LoadPendingDeliveries(ctx context.Context) ([]DeliveryEnvelope, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT presentation_id, envelope_json FROM watch_query_deliveries WHERE offered_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DeliveryEnvelope
	for rows.Next() {
		var id, stored string
		if err := rows.Scan(&id, &stored); err != nil {
			return nil, err
		}
		var env DeliveryEnvelope
		if err := json.Unmarshal([]byte(stored), &env); err != nil {
			return nil, fmt.Errorf("malformed pending delivery envelope %s: %w", id, err)
		}
		out = append(out, env)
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
    watch_id, handle, invocation_id,
    project_id, session_id, owner_id, role, visibility_fingerprint, workspace_id, baseline_id, included_results_json, catalog_version,
    sql_text, normalized_sql, database_operand, mode, params_json, attached_json, on_json, keys_json, since,
    repeat, delivery_mode, expires_at, standing, state, terminal_reason,
    position_json, complete, armed, multiset_json, keyed_json, result_digest,
    occurrence_epoch, examined_through, delivered_through, pending_occ_json,
    consecutive_sql_failures, contention_retry_idx, anchor_time, last_eval_id, last_boot_id, updated_at
) VALUES (
    ?1, ?2, ?3,
    ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12,
    ?13, ?14, ?15, ?16, ?17, ?18, ?19, ?20, ?21,
    ?22, ?23, ?24, ?25, ?26, ?27,
    ?28, ?29, ?30, ?31, ?32, ?33,
    ?34, ?35, ?36, ?37,
    ?38, ?39, ?40, ?41, ?42, ?43
)`,
		sub.WatchID, sub.Handle, sub.InvocationID,
		sub.Route.ProjectID, sub.Route.SessionID, sub.Route.OwnerID, sub.Route.Role, sub.Route.VisibilityFingerprint, sub.Route.WorkspaceID, sub.Route.BaselineID, f.includedResultsJSON, sub.CatalogVersion,
		sub.Request.SQL, f.normalized, sub.Request.Database, string(sub.Request.Mode), f.paramsJSON, f.attachedJSON, f.onJSON, f.keysJSON, string(sub.Request.Since),
		boolToInt(sub.Repeat), deliveryMode, f.expiresAt, boolToInt(sub.Standing), string(sub.State), string(sub.Terminal),
		f.posJSON, boolToInt(sub.Complete), boolToInt(sub.Armed), f.msJSON, f.keyedJSON, hex.EncodeToString(sub.ResultDigest[:]),
		sub.OccurrenceEpoch, sub.ExaminedThrough, sub.DeliveredThrough, f.pendingJSON,
		sub.ConsecutiveSQLFailures, sub.ContentionRetryIdx, sub.AnchorTime.UTC().Format(time.RFC3339Nano), sub.LastEvalID, sub.LastBootID, f.now,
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
    updated_at = ?23
WHERE watch_id = ?24 AND state != 'terminal'`,
		sub.Route.VisibilityFingerprint, sub.Route.WorkspaceID, sub.Route.BaselineID, f.includedResultsJSON, sub.CatalogVersion, string(sub.State), string(sub.Terminal),
		f.posJSON, boolToInt(sub.Complete), boolToInt(sub.Armed), f.msJSON, f.keyedJSON, hex.EncodeToString(sub.ResultDigest[:]),
		sub.OccurrenceEpoch, sub.ExaminedThrough, sub.DeliveredThrough, f.pendingJSON,
		sub.ConsecutiveSQLFailures, sub.ContentionRetryIdx, sub.AnchorTime.UTC().Format(time.RFC3339Nano), sub.LastEvalID, sub.LastBootID, f.now,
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
		return notLiveError(ctx, tx, sub.WatchID)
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
