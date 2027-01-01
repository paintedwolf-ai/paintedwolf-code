package queryengine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
)

// SQLDeliveryArbiter offers a subscription's fires to the waits of its session.
// A fire is one row of watch_query_deliveries from the evaluation that produced
// it until a stored message shows it. A wait that shows it, or a look that may
// take it back, holds the row in memory, so a refusal releases it and a restart
// holds none.
type SQLDeliveryArbiter struct {
	db       db.Handle
	retained RetainedBodyStore
	onEffect func(DeliveryEnvelope)
	// released are told which session's wait is done with a fire.
	released []func(sessionID string)

	mu   sync.Mutex
	held map[string]*hold
	// unstored holds the fires whose rows may not be written to disk.
	unstored map[string]DeliveryEnvelope

	waitersMu sync.Mutex
	nextToken int64
	waiters   map[string]map[int64]chan struct{}
}

// hold keeps a fire for one wait, or for one look that may take it back.
type hold struct {
	look bool
	// missed says that somebody asked for the fire meanwhile and has to ask again.
	missed bool
}

var _ PresentationArbiter = (*SQLDeliveryArbiter)(nil)

// NewSQLDeliveryArbiter creates a delivery arbiter backed by database, which
// reads the rows of a fire from retained. Optional onEffect runs once for each
// fire offered.
func NewSQLDeliveryArbiter(database db.Handle, retained RetainedBodyStore, onEffect func(DeliveryEnvelope)) *SQLDeliveryArbiter {
	return &SQLDeliveryArbiter{
		db: database, retained: retained, onEffect: onEffect,
		waiters:  map[string]map[int64]chan struct{}{},
		held:     map[string]*hold{},
		unstored: map[string]DeliveryEnvelope{},
	}
}

// Fire is a reserved fire. Release ends the reservation: a message that shows
// the fire has closed it by then, and otherwise the next wait gets it.
type Fire struct {
	ID       string
	Envelope DeliveryEnvelope
	Release  func()
}

// Present offers the fire that the evaluation recorded under reservationID.
// Offering it again changes nothing. A row that is gone was withdrawn with its
// subscription.
func (a *SQLDeliveryArbiter) Present(ctx context.Context, reservationID string, env DeliveryEnvelope) error {
	if a == nil || a.db == nil {
		return errors.New("delivery arbiter database is nil")
	}
	if reservationID == "" {
		return errors.New("presentation reservation ID is required")
	}
	offered := env
	offered.Rows = nil
	envelope, err := json.Marshal(offered)
	if err != nil {
		return err
	}
	keepStored := len(env.Rows) > 0
	if slices.ContainsFunc(env.Rows, func(r Row) bool { return !r.Persistable }) {
		a.mu.Lock()
		a.unstored[reservationID] = env
		a.mu.Unlock()
	}
	offeredNow, err := a.offer(ctx, reservationID, env, string(envelope), keepStored)
	if err != nil {
		return err
	}
	if !offeredNow {
		// It was offered before, or its subscription took it back meanwhile.
		a.mu.Lock()
		a.forgetUnlessUnread(ctx, reservationID)
		a.mu.Unlock()
		return nil
	}
	if a.onEffect != nil {
		a.onEffect(env)
	}
	a.LookAgain(env.Handle)
	return nil
}

// offer marks the fire offered and records that its session was not told of it.
func (a *SQLDeliveryArbiter) offer(ctx context.Context, id string, env DeliveryEnvelope, envelope string, keepStored bool) (offered bool, err error) {
	at := time.Now().UTC()
	err = db.InTx(ctx, a.db, db.New(a.db), nil, func(_ *db.Queries, tx *sql.Tx) error {
		// The recorded envelope says how its rows are stored. Only one without rows
		// may have changed since, such as one a narrowed grant emptied.
		res, err := tx.ExecContext(ctx, `
UPDATE watch_query_deliveries
SET offered_at = ?1, visibility_fingerprint = ?2,
    envelope_json = CASE WHEN ?3 THEN envelope_json ELSE ?4 END, row_bytes = ?5
WHERE presentation_id = ?6 AND offered_at IS NULL`,
			at.Format(time.RFC3339Nano), env.VisibilityFingerprint, keepStored, envelope, env.RowBytes, id)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil || affected == 0 {
			return err
		}
		offered = true
		var sessionID string
		var mode DeliveryMode
		if err := tx.QueryRowContext(ctx, `
SELECT fire.session_id, sub.delivery_mode
FROM watch_query_deliveries fire JOIN watch_query_subscriptions sub ON sub.watch_id = fire.watch_id
WHERE fire.presentation_id = ?1`, id).Scan(&sessionID, &mode); err != nil {
			return err
		}
		return owedresults.OpenWatchFireTx(ctx, tx, sessionID, id, mode == DeliverWake, at)
	})
	return offered && err == nil, err
}

// OnRelease adds what runs when a wait of a session is done with a fire.
func (a *SQLDeliveryArbiter) OnRelease(released func(sessionID string)) {
	a.released = append(a.released, released)
}

// Waiting counts the offered fires of handle that no message has shown and no
// wait or look holds.
func (a *SQLDeliveryArbiter) Waiting(ctx context.Context, sessionID, handle string) (waiting int, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	rows, err := a.db.QueryContext(ctx, `
SELECT presentation_id FROM watch_query_deliveries
WHERE handle = ?1 AND session_id = ?2 AND offered_at IS NOT NULL AND shown_at IS NULL
  AND presentation_id NOT IN (SELECT presentation_id FROM watch_fires_with_job)`, handle, sessionID)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return 0, err
		}
		if a.held[id] == nil {
			waiting++
		}
	}
	return waiting, rows.Err()
}

// LeaveWithJob records that a fire is in the output of a job. The message that
// tells the job's end shows it; without one, the next wait gets it.
func (a *SQLDeliveryArbiter) LeaveWithJob(ctx context.Context, id, jobHandle string) error {
	_, err := a.db.ExecContext(ctx, `UPDATE watch_query_deliveries SET job_handle = ?1 WHERE presentation_id = ?2 AND shown_at IS NULL`, jobHandle, id)
	return err
}

// OwesTurn reports whether a fire of a --deliver wake subscription was not told
// to the session and nobody holds it.
func (a *SQLDeliveryArbiter) OwesTurn(ctx context.Context, sessionID string) (owes bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	rows, err := a.db.QueryContext(ctx, `SELECT presentation_id FROM watch_fires_owed_turn WHERE session_id = ?`, sessionID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return false, err
		}
		if held := a.held[id]; held != nil {
			held.missed = true
		} else {
			owes = true
		}
	}
	return owes, rows.Err()
}

// Hold keeps a fire from every wait while a look decides whether to take it
// back. It returns false when the fire is held already.
func (a *SQLDeliveryArbiter) Hold(ctx context.Context, env DeliveryEnvelope) (release func(), ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := env.PresentationID
	if a.held[id] != nil {
		return nil, false
	}
	own := &hold{look: true}
	a.held[id] = own
	return func() { a.release(context.WithoutCancel(ctx), id, own, env.Handle, env.RecipientSessionID) }, true
}

// ForgetWithdrawn drops the rows held in memory for fires of a subscription that
// the store no longer holds.
func (a *SQLDeliveryArbiter) ForgetWithdrawn(ctx context.Context, watchID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, env := range a.unstored {
		if env.WatchID == watchID && a.held[id] == nil {
			a.forgetUnlessUnread(ctx, id)
		}
	}
}

// forgetUnlessUnread drops the rows held in memory for a fire once the store
// says that it was shown, taken back or replaced by a notice. The caller holds
// a.mu.
func (a *SQLDeliveryArbiter) forgetUnlessUnread(ctx context.Context, id string) {
	if _, ok := a.unstored[id]; !ok {
		return
	}
	var done bool
	err := a.db.QueryRowContext(ctx, `
SELECT shown_at IS NOT NULL OR row_bytes = 0 FROM watch_query_deliveries WHERE presentation_id = ?1`, id).Scan(&done)
	if done || errors.Is(err, sql.ErrNoRows) {
		delete(a.unstored, id)
	}
}

// ForgetSession drops the rows held in memory for a deleted session.
func (a *SQLDeliveryArbiter) ForgetSession(sessionID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	maps.DeleteFunc(a.unstored, func(_ string, env DeliveryEnvelope) bool { return env.RecipientSessionID == sessionID })
}

// RegisterWaiter subscribes to offers for a subscription handle. Several waits
// on one handle coexist; cancel removes only this one.
func (a *SQLDeliveryArbiter) RegisterWaiter(handle string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	a.waitersMu.Lock()
	defer a.waitersMu.Unlock()
	a.nextToken++
	token := a.nextToken
	if a.waiters[handle] == nil {
		a.waiters[handle] = map[int64]chan struct{}{}
	}
	a.waiters[handle][token] = ch
	return ch, func() {
		a.waitersMu.Lock()
		defer a.waitersMu.Unlock()
		delete(a.waiters[handle], token)
		if len(a.waiters[handle]) == 0 {
			delete(a.waiters, handle)
		}
	}
}

// Drained returns why the subscription that caller has under handle ended, when
// it ended and owes nothing more, or else nothing. A subscription ends in the transaction of its last
// fire, so one read decides. ErrAuthorityUnavailable says that caller has none,
// also once its session was deleted.
func (a *SQLDeliveryArbiter) Drained(ctx context.Context, handle string, caller RouteContext) (end TerminalReason, err error) {
	err = a.db.QueryRowContext(ctx, `
SELECT CASE WHEN state = 'terminal' AND NOT EXISTS (
    SELECT 1 FROM watch_query_deliveries fire WHERE fire.watch_id = sub.watch_id AND fire.shown_at IS NULL
      AND fire.presentation_id NOT IN (SELECT presentation_id FROM watch_fires_with_job)
) THEN terminal_reason ELSE '' END
FROM watch_query_subscriptions sub
WHERE handle = ?1 AND session_id = ?2 AND owner_id = ?3`, handle, caller.SessionID, caller.OwnerID).Scan(&end)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrAuthorityUnavailable
	}
	return end, err
}

// LookAgain wakes the waits on handle.
func (a *SQLDeliveryArbiter) LookAgain(handle string) {
	a.waitersMu.Lock()
	defer a.waitersMu.Unlock()
	for _, ch := range a.waiters[handle] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Reserve holds the oldest fire of handle that no message has shown and no other
// wait holds. It returns false when none waits or the oldest cannot be given yet,
// and ErrVisibilityChanged when it was captured under another visibility; it stays.
func (a *SQLDeliveryArbiter) Reserve(ctx context.Context, handle string, caller RouteContext) (Fire, bool, error) {
	if a == nil || a.db == nil {
		return Fire{}, false, errors.New("delivery arbiter database is nil")
	}
	if caller.SessionID == "" || caller.OwnerID == "" || caller.VisibilityFingerprint == "" {
		return Fire{}, false, ErrAuthorityUnavailable
	}
	fire, found, withheld, err := a.holdOldest(ctx, handle, caller)
	if err != nil {
		return Fire{}, false, err
	}
	if !found {
		if withheld {
			return Fire{}, false, ErrVisibilityChanged
		}
		return Fire{}, false, nil
	}
	if err := loadRetainedRows(ctx, a.retained, &fire.Envelope); err != nil {
		fire.Release()
		return Fire{}, false, err
	}
	return fire, true, nil
}

// holdOldest reads and holds under one lock. The hold of a wait ends only after
// the message closing its row is stored, and that of a look after the row is
// taken back, so a row read as open and not held is in no message and stays.
func (a *SQLDeliveryArbiter) holdOldest(ctx context.Context, handle string, caller RouteContext) (fire Fire, found, withheld bool, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	rows, err := a.db.QueryContext(ctx, `
SELECT presentation_id, envelope_json, visibility_fingerprint, row_bytes, offered_at IS NOT NULL
FROM watch_query_deliveries
WHERE handle = ?1 AND session_id = ?2 AND owner_id = ?3 AND shown_at IS NULL
  AND presentation_id NOT IN (SELECT presentation_id FROM watch_fires_with_job)
ORDER BY id`, handle, caller.SessionID, caller.OwnerID)
	if err != nil {
		return Fire{}, false, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, stored, visibility string
		var size int64
		var offered bool
		if err := rows.Scan(&id, &stored, &visibility, &size, &offered); err != nil {
			return Fire{}, false, false, err
		}
		held := a.held[id]
		if held != nil && !held.look {
			continue
		}
		// A later fire, such as the end of the watch, would close the earlier one
		// unread. The offer wakes the waits.
		if !offered {
			break
		}
		var env DeliveryEnvelope
		if err := json.Unmarshal([]byte(stored), &env); err != nil {
			return Fire{}, false, false, fmt.Errorf("malformed delivery envelope %s: %w", id, err)
		}
		if env.Reason != DeliveryTerminal && env.Reason != DeliveryBasisChanged && visibility != caller.VisibilityFingerprint {
			withheld = true
			break
		}
		if held != nil {
			held.missed = true
			break
		}
		if whole, ok := a.unstored[id]; ok && size > 0 {
			env = whole
		}
		own := &hold{}
		a.held[id] = own
		release := func() { a.release(context.WithoutCancel(ctx), id, own, handle, caller.SessionID) }
		return Fire{ID: id, Envelope: env, Release: release}, true, false, nil
	}
	return Fire{}, false, withheld, rows.Err()
}

// release ends own, the hold of one reader. Ending it again changes nothing for
// the reader after it.
func (a *SQLDeliveryArbiter) release(ctx context.Context, id string, own *hold, handle, sessionID string) {
	a.mu.Lock()
	if a.held[id] != own {
		a.mu.Unlock()
		return
	}
	delete(a.held, id)
	a.forgetUnlessUnread(ctx, id)
	a.mu.Unlock()
	// A look that nobody met changed nothing for the waits. Waking them would have
	// them ask for another look.
	if own.look && !own.missed {
		return
	}
	a.LookAgain(handle)
	for _, released := range a.released {
		released(sessionID)
	}
}
