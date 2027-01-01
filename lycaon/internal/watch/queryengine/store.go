package queryengine

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/watch"
)

// ErrSubscriptionTerminal is returned for a subscription that has ended in the
// store, so that a late write cannot bring it back.
var ErrSubscriptionTerminal = errors.New("subscription is already terminal in durable store")

// endedError is ErrSubscriptionTerminal with the reason the store holds.
type endedError struct{ reason TerminalReason }

func (e *endedError) Error() string { return ErrSubscriptionTerminal.Error() + ": " + string(e.reason) }
func (e *endedError) Unwrap() error { return ErrSubscriptionTerminal }

var errSubscriptionPaused = errors.New("subscription paused before evaluation was stored")

// notLiveError says why a write that needs a live subscription changed no row.
func notLiveError(ctx context.Context, q rowReader, watchID string) error {
	var reason string
	var paused bool
	err := q.QueryRowContext(ctx, `SELECT terminal_reason, paused AND state != 'terminal' FROM watch_query_subscriptions WHERE watch_id = ?1`, watchID).Scan(&reason, &paused)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSubscriptionGone
	}
	if err != nil {
		return err
	}
	if paused {
		return errSubscriptionPaused
	}
	return &endedError{reason: TerminalReason(reason)}
}

// ErrSubscriptionGone is returned for a subscription whose row was deleted with
// its session.
var ErrSubscriptionGone = errors.New("subscription was deleted with its session")

// ErrFireShown is returned when a message showed a fire before it could be taken
// back.
var ErrFireShown = errors.New("subscription fire was shown before it could be taken back")

// ErrTooManySubscriptions is returned when a session holds MaxLiveSubscriptions.
var ErrTooManySubscriptions = errors.New("session holds the most live subscriptions it may")

// EvaluationSettles is what an evaluation closes besides its own state: the fires
// it replaces, and a stop of collecting that it goes on after.
type EvaluationSettles struct {
	TakenBack []string
	Held      bool
}

// DurableStore persists query subscription state and pending deliveries in
// SQLite using single-transaction owner operations so a fresh Engine recovers
// cleanly across restarts.
type DurableStore interface {
	// RegisterAtomic inserts a subscription as its first evaluation left it, with
	// the fire of that evaluation, unless its session was stopped or holds
	// MaxLiveSubscriptions already. ended is asked after the insert and before the
	// commit: when it returns an error nothing is stored, and an end that comes
	// later finds the row.
	RegisterAtomic(ctx context.Context, sub *Subscription, owed []DeliveryEnvelope, ended func() error) error
	// CommitEvaluationAtomic persists the updated cursor, baseline and pending
	// delivery envelopes in one transaction, unless the watch ended or paused.
	// It deletes the taken-back fires with them, and returns ErrFireShown when a
	// message has shown one of them meanwhile.
	// Returns ErrSubscriptionTerminal if the row has ended, and
	// ErrSubscriptionGone if it was deleted.
	CommitEvaluationAtomic(ctx context.Context, sub *Subscription, pending []DeliveryEnvelope, settles EvaluationSettles) error
	// Unread returns the bytes of the rows that no message of the session has
	// shown, and whether they had stopped watchID from collecting.
	Unread(ctx context.Context, sessionID, watchID string) (int64, bool, error)
	// Hold records that watchID stopped collecting.
	Hold(ctx context.Context, watchID string) error
	// FiresUnderOtherVisibility loads the fires of watchID that no message has
	// shown and that were captured under another visibility than fingerprint.
	FiresUnderOtherVisibility(ctx context.Context, watchID, fingerprint string) ([]DeliveryEnvelope, error)
	// ReplaceFireWithNotice puts a notice without rows in the place of a fire that
	// no message has shown, and deletes the rows of the fire.
	ReplaceFireWithNotice(ctx context.Context, notice DeliveryEnvelope) error
	// TakeBackPaused stores what the paused sub owes again, puts notice in the place
	// of one fire and deletes the taken-back ones, in one transaction. It returns
	// ErrFireShown when a message has shown one of them meanwhile.
	TakeBackPaused(ctx context.Context, sub *Subscription, notice DeliveryEnvelope, takenBack []string) error
	// CommitPresentation drops the delivery of presentationID, which the engine is
	// done with, unless it was offered to its reader.
	CommitPresentation(ctx context.Context, presentationID string) error
	// CancelAtomic marks watchID terminal in one transaction so a restart cannot
	// reactivate it.
	CancelAtomic(ctx context.Context, watchID string, reason TerminalReason) error
	// CancelWithNoticeAtomic marks watchID terminal, withdraws the deliveries that
	// its reason takes back, and durably persists the owed terminal notice in one
	// transaction. The working state of the evaluation goes with it. Returns
	// ErrSubscriptionGone, and stores no notice, when the row was deleted.
	CancelWithNoticeAtomic(ctx context.Context, watchID string, reason TerminalReason, notice *DeliveryEnvelope) error
	// ReplaceUnreadable takes back every fire of an ended watch that no message has
	// shown and owes notice in their place. It returns false when there was none.
	ReplaceUnreadable(ctx context.Context, notice DeliveryEnvelope) (bool, error)
	// Discard deletes a subscription with every fire it still owes.
	Discard(ctx context.Context, watchID string) error
	// EndSessionsTx ends the live subscriptions of sessionIDs inside tx, each with
	// the notice that it owes. Fires that were not offered yet stay owed.
	EndSessionsTx(ctx context.Context, tx *sql.Tx, sessionIDs []string, reason TerminalReason, notice func(*Subscription) DeliveryEnvelope) error
	// SetPaused holds back or releases the evaluations of a live subscription.
	SetPaused(ctx context.Context, watchID string, paused bool) error
	// SetDeliveryMode stores whether a live subscription's fires wake their reader
	// or wait to be collected.
	SetDeliveryMode(ctx context.Context, watchID string, deliveryMode DeliveryMode) error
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

// NewSQLStore keeps subscriptions and fires in database, and the rows of the
// fires in retained.
func NewSQLStore(database db.Handle, retained RetainedBodyStore) *SQLStore {
	return &SQLStore{db: database, retained: retained}
}

// Retained returns the configured RetainedBodyStore for this SQLStore.
func (s *SQLStore) Retained() RetainedBodyStore {
	if s == nil {
		return nil
	}
	return s.retained
}

func (s *SQLStore) RegisterAtomic(ctx context.Context, sub *Subscription, owed []DeliveryEnvelope, ended func() error) error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.saveWithFires(ctx, sub, owed, func(tx *sql.Tx) error {
		stopped, err := watch.SessionStoppedTx(ctx, tx, sub.Route.SessionID)
		if err != nil {
			return err
		}
		if stopped {
			return watch.ErrSessionStopped
		}
		if sub.State != StateTerminal {
			var live int
			if err := tx.QueryRowContext(ctx, `
SELECT count(*) FROM watch_query_subscriptions WHERE session_id = ?1 AND state != 'terminal'`, sub.Route.SessionID).Scan(&live); err != nil {
				return err
			}
			if live >= MaxLiveSubscriptions {
				return ErrTooManySubscriptions
			}
		}
		if err := insertSubscriptionTx(ctx, tx, sub); err != nil {
			return err
		}
		return ended()
	})
}

func (s *SQLStore) CommitEvaluationAtomic(ctx context.Context, sub *Subscription, pending []DeliveryEnvelope, settles EvaluationSettles) error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.saveWithFires(ctx, sub, pending, func(tx *sql.Tx) error {
		if err := updateNonTerminalSubscriptionTx(ctx, tx, sub); err != nil {
			return err
		}
		if settles.Held {
			if _, err := tx.ExecContext(ctx, `UPDATE watch_query_subscriptions SET held = 0 WHERE watch_id = ?1`, sub.WatchID); err != nil {
				return err
			}
		}
		for _, id := range settles.TakenBack {
			if err := withdrawFireTx(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// withdrawFireTx takes back a fire that no message has shown, with its rows and
// the turn it owes.
func withdrawFireTx(ctx context.Context, tx *sql.Tx, id string) error {
	if err := dropFireRowsTx(ctx, tx, id); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM watch_query_deliveries WHERE presentation_id = ?1 AND shown_at IS NULL`, id)
	if err != nil {
		return err
	}
	if gone, err := res.RowsAffected(); err != nil {
		return err
	} else if gone == 0 {
		return ErrFireShown
	}
	return owedresults.WithdrawWatchFireTx(ctx, tx, id)
}

// withdrawFiresTx takes back the fires of a watch that no message has shown, or
// only those that were not offered. The notice of an end holds no data and
// stays. It returns how many it took back.
func withdrawFiresTx(ctx context.Context, tx *sql.Tx, watchID string, offeredToo bool) (int, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT presentation_id FROM watch_query_deliveries
WHERE watch_id = ?1 AND shown_at IS NULL AND (?2 OR offered_at IS NULL) AND json_extract(envelope_json, '$.reason') != ?3`,
		watchID, offeredToo, string(DeliveryTerminal))
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := withdrawFireTx(ctx, tx, id); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

func (s *SQLStore) Discard(ctx context.Context, watchID string) error {
	if s == nil || s.db == nil {
		return nil
	}
	return db.InTx(ctx, s.db, db.New(s.db), nil, func(_ *db.Queries, tx *sql.Tx) error {
		if err := owedresults.WithdrawWatchTx(ctx, tx, watchID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM watch_query_subscriptions WHERE watch_id = ?1`, watchID)
		return err
	})
}

func (s *SQLStore) ReplaceUnreadable(ctx context.Context, notice DeliveryEnvelope) (bool, error) {
	if s == nil || s.db == nil {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	withdrawn, err := withdrawFiresTx(ctx, tx, notice.WatchID, true)
	if err != nil || withdrawn == 0 {
		return false, err
	}
	if err := insertPendingDeliveryTx(ctx, tx, notice); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// saveWithFires commits what save writes together with the fires of sub. A fire
// that brings the session's unread rows to MaxUnreadBytes says so.
func (s *SQLStore) saveWithFires(ctx context.Context, sub *Subscription, fires []DeliveryEnvelope, save func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := save(tx); err != nil {
		return err
	}
	unread, err := unreadBytes(ctx, tx, sub.Route.SessionID)
	if err != nil {
		return err
	}
	for i := range fires {
		if fires[i].RowBytes > 0 {
			unread += fires[i].RowBytes
			fires[i].CollectingStopped = unread >= MaxUnreadBytes
		}
		env := fires[i]
		kept, err := prepareEnvelopeForPersistence(ctx, tx, env, s.retained)
		if err != nil {
			return err
		}
		if err := insertPendingDeliveryTx(ctx, tx, kept); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type rowReader interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func unreadBytes(ctx context.Context, q rowReader, sessionID string) (unread int64, err error) {
	err = q.QueryRowContext(ctx, `
SELECT coalesce(sum(row_bytes), 0) FROM watch_query_deliveries WHERE session_id = ?1 AND shown_at IS NULL`, sessionID).Scan(&unread)
	return unread, err
}

func (s *SQLStore) Unread(ctx context.Context, sessionID, watchID string) (unread int64, held bool, err error) {
	if s == nil || s.db == nil {
		return 0, false, nil
	}
	if unread, err = unreadBytes(ctx, s.db, sessionID); err != nil {
		return 0, false, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT held FROM watch_query_subscriptions WHERE watch_id = ?1`, watchID).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return unread, held, err
}

func (s *SQLStore) Hold(ctx context.Context, watchID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE watch_query_subscriptions SET held = 1 WHERE watch_id = ?1`, watchID)
	return err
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
		if _, err := withdrawFiresTx(ctx, tx, watchID, reason.losesRead()); err != nil {
			return err
		}
	}
	if notice == nil {
		return nil
	}
	return insertPendingDeliveryTx(ctx, tx, *notice)
}

func (s *SQLStore) SetPaused(ctx context.Context, watchID string, paused bool) error {
	if s == nil || s.db == nil {
		return nil
	}
	return updateLive(ctx, s.db, `paused = ?1`, boolToInt(paused), watchID)
}

func (s *SQLStore) SetDeliveryMode(ctx context.Context, watchID string, deliveryMode DeliveryMode) error {
	if s == nil || s.db == nil {
		return nil
	}
	return db.InTx(ctx, s.db, db.New(s.db), nil, func(_ *db.Queries, tx *sql.Tx) error {
		if err := updateLive(ctx, tx, `delivery_mode = ?1`, string(deliveryMode), watchID); err != nil {
			return err
		}
		return owedresults.SetWatchFiresWakeTx(ctx, tx, watchID, deliveryMode == DeliverWake)
	})
}

func updateLive(ctx context.Context, conn db.DBTX, set string, value any, watchID string) error {
	res, err := conn.ExecContext(ctx, `UPDATE watch_query_subscriptions SET `+set+`, updated_at = ?2
WHERE watch_id = ?3 AND state != 'terminal'`, value, time.Now().UTC().Format(time.RFC3339Nano), watchID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return notLiveError(ctx, conn, watchID)
	}
	return nil
}

func (s *SQLStore) FiresUnderOtherVisibility(ctx context.Context, watchID, fingerprint string) ([]DeliveryEnvelope, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	return s.queryFires(ctx, `watch_id = ?1 AND shown_at IS NULL AND visibility_fingerprint != ?2`, watchID, fingerprint)
}

func (s *SQLStore) ReplaceFireWithNotice(ctx context.Context, notice DeliveryEnvelope) error {
	if s == nil || s.db == nil {
		return nil
	}
	return db.InTx(ctx, s.db, db.New(s.db), nil, func(_ *db.Queries, tx *sql.Tx) error {
		_, err := replaceFireTx(ctx, tx, notice)
		return err
	})
}

func (s *SQLStore) TakeBackPaused(ctx context.Context, sub *Subscription, notice DeliveryEnvelope, takenBack []string) error {
	if s == nil || s.db == nil {
		return nil
	}
	f, err := serializeSubFields(sub)
	if err != nil {
		return err
	}
	return db.InTx(ctx, s.db, db.New(s.db), nil, func(_ *db.Queries, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
UPDATE watch_query_subscriptions SET armed = ?1, pending_occ_json = ?2, updated_at = ?3
WHERE watch_id = ?4 AND state != 'terminal'`, boolToInt(sub.Armed), f.pendingJSON, f.now, sub.WatchID)
		if err != nil {
			return err
		}
		if live, err := res.RowsAffected(); err != nil {
			return err
		} else if live == 0 {
			return notLiveError(ctx, tx, sub.WatchID)
		}
		if replaced, err := replaceFireTx(ctx, tx, notice); err != nil {
			return err
		} else if !replaced {
			return ErrFireShown
		}
		for _, id := range takenBack {
			if err := withdrawFireTx(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
}

// replaceFireTx puts notice in the place of a fire. It returns false when a
// message has shown the fire.
func replaceFireTx(ctx context.Context, tx *sql.Tx, notice DeliveryEnvelope) (bool, error) {
	envelope, err := json.Marshal(notice)
	if err != nil {
		return false, err
	}
	if err := dropFireRowsTx(ctx, tx, notice.PresentationID); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `
UPDATE watch_query_deliveries SET envelope_json = ?1, row_bytes = 0, visibility_fingerprint = ?2
WHERE presentation_id = ?3 AND shown_at IS NULL`, string(envelope), notice.VisibilityFingerprint, notice.PresentationID)
	if err != nil {
		return false, err
	}
	replaced, err := res.RowsAffected()
	return replaced > 0, err
}

// dropFireRowsTx deletes the rows kept for a fire that no message has shown.
func dropFireRowsTx(ctx context.Context, tx *sql.Tx, presentationID string) error {
	_, err := tx.ExecContext(ctx, `
DELETE FROM watch_query_retained_bodies WHERE handle IN (
    SELECT json_extract(envelope_json, '$.retained_body_handle') FROM watch_query_deliveries
    WHERE presentation_id = ?1 AND shown_at IS NULL)`, presentationID)
	return err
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
       project_id, session_id, owner_id, role, visibility_fingerprint, root_id, baseline_id, included_results_json,
       sql_text, database_operand, mode, params_json, attached_json, on_json, keys_json, since,
       repeat, delivery_mode, expires_at, standing, state, terminal_reason,
       position_json, complete, armed, multiset_json, keyed_json, result_digest,
       occurrence_epoch, examined_through, delivered_through, pending_occ_json,
       consecutive_sql_failures, anchor_time, last_eval_id, last_boot_id, paused, saved_objects_json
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
	return s.queryFires(ctx, `offered_at IS NULL`)
}

// queryFires returns the fires it could read, and an ItemError for each other one.
func (s *SQLStore) queryFires(ctx context.Context, where string, args ...any) ([]DeliveryEnvelope, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT presentation_id, envelope_json, row_bytes FROM watch_query_deliveries WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DeliveryEnvelope
	unread := bootrecovery.Items{Kind: "watch delivery"}
	for rows.Next() {
		var id, stored string
		var size int64
		if err := rows.Scan(&id, &stored, &size); err != nil {
			return nil, err
		}
		var env DeliveryEnvelope
		if err := json.Unmarshal([]byte(stored), &env); err != nil {
			unread.Fail(id, err)
			continue
		}
		env.RowBytes = size
		out = append(out, env)
	}
	return out, errors.Join(unread.Err(), rows.Err())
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
		deliveryMode = DeliverWake
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO watch_query_subscriptions (
    watch_id, handle, invocation_id,
    project_id, session_id, owner_id, role, visibility_fingerprint, root_id, baseline_id, included_results_json,
    sql_text, database_operand, mode, params_json, attached_json, on_json, keys_json, since,
    repeat, delivery_mode, expires_at, standing, state, terminal_reason,
    position_json, complete, armed, multiset_json, keyed_json, result_digest,
    occurrence_epoch, examined_through, delivered_through, pending_occ_json,
    consecutive_sql_failures, anchor_time, last_eval_id, last_boot_id, updated_at, saved_objects_json
) VALUES (
    ?1, ?2, ?3,
    ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11,
    ?12, ?13, ?14, ?15, ?16, ?17, ?18, ?19,
    ?20, ?21, ?22, ?23, ?24, ?25,
    ?26, ?27, ?28, ?29, ?30, ?31,
    ?32, ?33, ?34, ?35,
    ?36, ?37, ?38, ?39, ?40, ?41
)`,
		sub.WatchID, sub.Handle, sub.InvocationID,
		sub.Route.ProjectID, sub.Route.SessionID, sub.Route.OwnerID, sub.Route.Role, sub.Route.VisibilityFingerprint, sub.Route.RootID, sub.Route.BaselineID, f.includedResultsJSON,
		sub.Request.SQL, sub.Request.Database, string(sub.Request.Mode), f.paramsJSON, f.attachedJSON, f.onJSON, f.keysJSON, string(sub.Request.Since),
		boolToInt(sub.Repeat), string(deliveryMode), f.expiresAt, boolToInt(sub.Standing), string(sub.State), string(sub.Terminal),
		f.posJSON, boolToInt(sub.Complete), boolToInt(sub.Armed), f.msJSON, f.keyedJSON, hex.EncodeToString(sub.Baseline.Digest[:]),
		sub.Occurrences.Epoch, sub.Occurrences.ExaminedThrough, sub.Occurrences.DeliveredThrough, f.pendingJSON,
		sub.Retry.SQLFailures, sub.AnchorTime.UTC().Format(time.RFC3339Nano), sub.LastEvalID, sub.LastBootID, f.now, f.savedJSON,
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
    root_id = ?2,
    baseline_id = ?3,
    included_results_json = ?4,
    state = ?5,
    terminal_reason = ?6,
    position_json = ?7,
    complete = ?8,
    armed = ?9,
    multiset_json = ?10,
    keyed_json = ?11,
    result_digest = ?12,
    occurrence_epoch = ?13,
    examined_through = ?14,
    delivered_through = ?15,
    pending_occ_json = ?16,
    consecutive_sql_failures = ?17,
    anchor_time = ?18,
    last_eval_id = ?19,
    last_boot_id = ?20,
    updated_at = ?21
WHERE watch_id = ?22 AND state != 'terminal' AND paused = 0`,
		sub.Route.VisibilityFingerprint, sub.Route.RootID, sub.Route.BaselineID, f.includedResultsJSON, string(sub.State), string(sub.Terminal),
		f.posJSON, boolToInt(sub.Complete), boolToInt(sub.Armed), f.msJSON, f.keyedJSON, hex.EncodeToString(sub.Baseline.Digest[:]),
		sub.Occurrences.Epoch, sub.Occurrences.ExaminedThrough, sub.Occurrences.DeliveredThrough, f.pendingJSON,
		sub.Retry.SQLFailures, sub.AnchorTime.UTC().Format(time.RFC3339Nano), sub.LastEvalID, sub.LastBootID, f.now,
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
    presentation_id, watch_id, handle, session_id, owner_id, visibility_fingerprint, envelope_json, row_bytes, created_at
) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)
ON CONFLICT(presentation_id) DO NOTHING`,
		env.PresentationID, env.WatchID, env.Handle, env.RecipientSessionID, env.RecipientOwnerID, env.VisibilityFingerprint, string(b), env.RowBytes, now)
	return err
}
