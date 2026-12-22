package queryengine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
)

// SQLDeliveryArbiter is the durable presentation arbiter and handle delivery
// ledger backed by watch_query_deliveries.
//
// Properties:
//   - Present(ctx, reservationID, env) is strictly idempotent via UNIQUE(presentation_id):
//     acknowledgement loss after Present never produces a duplicate row or
//     recipient-visible effect across retries or fresh-engine restarts.
//   - Multiple concurrent waiters on the same watchID or handle each receive a
//     unique registration (never overwriting a sibling waiter) and clean up
//     independently on timeout or cancellation.
//   - ClaimNextForHandle atomically claims durable deliveries scoped strictly
//     to (handle, session_id, owner_id) with visibility-fingerprint checks.
type SQLDeliveryArbiter struct {
	db       db.Handle
	onEffect func(DeliveryEnvelope)

	mu        sync.Mutex
	nextToken int64
	waiters   map[string]map[int64]chan DeliveryEnvelope
}

var _ PresentationArbiter = (*SQLDeliveryArbiter)(nil)

// NewSQLDeliveryArbiter creates a durable delivery arbiter backed by db.
// Optional onEffect runs ONCE per unique PresentationID committed to SQLite.
func NewSQLDeliveryArbiter(database db.Handle, onEffect func(DeliveryEnvelope)) *SQLDeliveryArbiter {
	return &SQLDeliveryArbiter{
		db:       database,
		onEffect: onEffect,
		waiters:  map[string]map[int64]chan DeliveryEnvelope{},
	}
}

func (a *SQLDeliveryArbiter) Present(ctx context.Context, reservationID string, env DeliveryEnvelope) error {
	if a == nil || a.db == nil {
		return errors.New("delivery arbiter database is nil")
	}
	presID := reservationID
	if presID == "" {
		presID = env.PresentationID
	}
	if presID == "" {
		return errors.New("presentation reservation ID is required")
	}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := a.db.ExecContext(ctx, `
INSERT INTO watch_query_deliveries (
    presentation_id, watch_id, handle, session_id, owner_id, visibility_fingerprint, envelope_json, claimed, created_at
) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, 0, ?8)
ON CONFLICT(presentation_id) DO NOTHING`,
		presID, env.WatchID, env.Handle, env.RecipientSessionID, env.RecipientOwnerID, env.VisibilityFingerprint, string(b), now)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		// Already presented under this reservation ID: idempotent no-op!
		return nil
	}
	if a.onEffect != nil {
		a.onEffect(env)
	}
	a.wakeWaiters(env)
	return nil
}

// RegisterWaiter subscribes to notifications for key (either a watchID for
// one-shot query waits or a subscription handle for `wait <handle>`). Multiple
// concurrent waiters on the same key coexist cleanly; cancel removes ONLY this
// waiter.
func (a *SQLDeliveryArbiter) RegisterWaiter(key string) (<-chan DeliveryEnvelope, func()) {
	ch := make(chan DeliveryEnvelope, 1)
	a.mu.Lock()
	a.nextToken++
	tok := a.nextToken
	if a.waiters[key] == nil {
		a.waiters[key] = map[int64]chan DeliveryEnvelope{}
	}
	a.waiters[key][tok] = ch
	a.mu.Unlock()
	return ch, func() {
		a.mu.Lock()
		if group, ok := a.waiters[key]; ok {
			delete(group, tok)
			if len(group) == 0 {
				delete(a.waiters, key)
			}
		}
		a.mu.Unlock()
	}
}

func (a *SQLDeliveryArbiter) wakeWaiters(env DeliveryEnvelope) {
	a.mu.Lock()
	var targets []chan DeliveryEnvelope
	// Route one-shot query waits by WatchID ONLY (never double-queue by Handle
	// when a WatchID waiter exists); otherwise wake Handle waiters.
	if group, ok := a.waiters[env.WatchID]; ok && len(group) > 0 {
		for _, ch := range group {
			targets = append(targets, ch)
		}
	} else if env.Handle != "" {
		if group, ok := a.waiters[env.Handle]; ok {
			for _, ch := range group {
				targets = append(targets, ch)
			}
		}
	}
	a.mu.Unlock()

	for _, ch := range targets {
		select {
		case ch <- env:
		default:
		}
	}
}

// ClaimNextForHandle atomically claims the oldest unclaimed delivery for handle
// owned by caller (matching SessionID and OwnerID). Returns (env, true, nil)
// when a matching delivery was claimed, or (zero, false, nil) when none is
// currently queued.
func (a *SQLDeliveryArbiter) ClaimNextForHandle(ctx context.Context, handle string, caller RouteContext) (DeliveryEnvelope, bool, error) {
	if a == nil || a.db == nil {
		return DeliveryEnvelope{}, false, errors.New("delivery arbiter database is nil")
	}
	if caller.SessionID == "" || caller.OwnerID == "" || caller.VisibilityFingerprint == "" {
		return DeliveryEnvelope{}, false, ErrAuthorityUnavailable
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return DeliveryEnvelope{}, false, err
	}
	var id int64
	var envRaw, visFP string
	err = tx.QueryRowContext(ctx, `
SELECT id, envelope_json, visibility_fingerprint
FROM watch_query_deliveries
WHERE handle = ?1 AND session_id = ?2 AND owner_id = ?3 AND claimed = 0
ORDER BY id ASC
LIMIT 1`, handle, caller.SessionID, caller.OwnerID).Scan(&id, &envRaw, &visFP)
	if err != nil {
		_ = tx.Rollback()
		if errors.Is(err, sql.ErrNoRows) {
			return DeliveryEnvelope{}, false, nil
		}
		return DeliveryEnvelope{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE watch_query_deliveries SET claimed = 1 WHERE id = ?1`, id); err != nil {
		_ = tx.Rollback()
		return DeliveryEnvelope{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return DeliveryEnvelope{}, false, err
	}
	var env DeliveryEnvelope
	if err := json.Unmarshal([]byte(envRaw), &env); err != nil {
		return DeliveryEnvelope{}, false, err
	}
	// Visibility narrowing guard on claimed handle delivery.
	if env.Reason != DeliveryTerminal && env.Reason != DeliveryBasisChanged &&
		(visFP == "" || visFP != caller.VisibilityFingerprint) {
		return DeliveryEnvelope{}, false, ErrAuthorityUnavailable
	}
	return env, true, nil
}

// DeliveredCount returns the number of unique presentations durably recorded
// for watchID.
func (a *SQLDeliveryArbiter) DeliveredCount(ctx context.Context, watchID string) (int, error) {
	if a == nil || a.db == nil {
		return 0, nil
	}
	var count int
	err := a.db.QueryRowContext(ctx, `SELECT count(*) FROM watch_query_deliveries WHERE watch_id = ?1`, watchID).Scan(&count)
	return count, err
}
