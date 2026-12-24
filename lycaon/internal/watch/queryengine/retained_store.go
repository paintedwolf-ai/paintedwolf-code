package queryengine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch"
)

// ErrRetainedStoreRequired is returned when persisting persistable watch rows
// without a configured RetainedBodyStore (no raw JSON fallback is permitted).
var ErrRetainedStoreRequired = errors.New("retained body store is required for persistable watch rows")

// SQLRetainedBodyStore persists screened persistable watch row payloads in
// watch_query_retained_bodies with explicit lifetime enforcement (SD21 §13).
type SQLRetainedBodyStore struct {
	db        db.Handle
	clock     watch.Clock
	screen    func(string) string
	screenErr func(context.Context, string) (string, error)
	seq       atomic.Int64
}

var _ RetainedBodyStore = (*SQLRetainedBodyStore)(nil)

// NewSQLRetainedBodyStore constructs a durable retained-body store backed by db.
// screen is applied to every text field before persistence.
func NewSQLRetainedBodyStore(database db.Handle, clk watch.Clock, screen func(string) string) *SQLRetainedBodyStore {
	if clk == nil {
		clk = watch.RealClock{}
	}
	return &SQLRetainedBodyStore{db: database, clock: clk, screen: screen}
}

// NewSQLRetainedBodyStoreStrict constructs a durable retained-body store that
// requires screen to succeed for every persisted text value; missing screening
// authority fails closed with ErrScreeningUnavailable instead of storing
// unscreened text.
func NewSQLRetainedBodyStoreStrict(database db.Handle, clk watch.Clock, screen func(context.Context, string) (string, error)) *SQLRetainedBodyStore {
	if clk == nil {
		clk = watch.RealClock{}
	}
	if screen == nil {
		screen = func(context.Context, string) (string, error) {
			return "", ErrScreeningUnavailable
		}
	}
	return &SQLRetainedBodyStore{db: database, clock: clk, screenErr: screen}
}

func (s *SQLRetainedBodyStore) StoreRetainedRows(ctx context.Context, tx Execer, watchID, refID string, rows []Row, expiresAt time.Time) (string, error) {
	if s == nil || s.db == nil {
		return "", ErrRetainedStoreRequired
	}
	screened := make([]Row, len(rows))
	for i, r := range rows {
		cp := r
		cp.Values = make([]sqlshape.ParamValue, len(r.Values))
		for j, v := range r.Values {
			if v.Type == sqlshape.ParamText {
				if s.screenErr != nil {
					redacted, err := s.screenErr(ctx, v.Text)
					if err != nil {
						return "", err
					}
					v.Text = redacted
				} else if s.screen != nil {
					v.Text = s.screen(v.Text)
				}
			}
			cp.Values[j] = v
		}
		screened[i] = cp
	}
	b, err := json.Marshal(screened)
	if err != nil {
		return "", err
	}
	now := s.clock.Now().UTC()
	if expiresAt.IsZero() {
		expiresAt = now.Add(RetainedRowsLifetime)
	}
	// The stored fraction varies in length, so the text comparison keeps the
	// last second.
	if _, err := tx.ExecContext(ctx, `DELETE FROM watch_query_retained_bodies WHERE expires_at < ?1`, now.Add(-time.Second).Format(time.RFC3339)); err != nil {
		return "", err
	}
	n := s.seq.Add(1)
	handle := fmt.Sprintf("retbody_%s_%s_%d_%d", watchID, refID, now.UnixNano(), n)
	res, err := tx.ExecContext(ctx, `
INSERT INTO watch_query_retained_bodies (handle, watch_id, body_json, expires_at, created_at)
SELECT ?1, watch_id, ?3, ?4, ?5 FROM watch_query_subscriptions WHERE watch_id = ?2`,
		handle, watchID, string(b), expiresAt.UTC().Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	if err != nil {
		return "", err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return "", err
	}
	if affected == 0 {
		return "", ErrSubscriptionGone
	}
	return handle, nil
}

func (s *SQLRetainedBodyStore) LoadRetainedRows(ctx context.Context, handle string) ([]Row, error) {
	if s == nil || s.db == nil || handle == "" {
		return nil, ErrEvidenceExpired
	}
	var bodyJSON, expRaw string
	err := s.db.QueryRowContext(ctx, `
SELECT body_json, expires_at FROM watch_query_retained_bodies WHERE handle = ?1`, handle).Scan(&bodyJSON, &expRaw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrEvidenceExpired
		}
		return nil, err
	}
	exp, err := time.Parse(time.RFC3339Nano, expRaw)
	if err != nil {
		return nil, fmt.Errorf("malformed retained body expires_at for %s: %w", handle, err)
	}
	if !s.clock.Now().Before(exp) {
		if err := s.DeleteRetainedRows(ctx, handle); err != nil {
			return nil, err
		}
		return nil, ErrEvidenceExpired
	}
	var rows []Row
	if err := json.Unmarshal([]byte(bodyJSON), &rows); err != nil {
		return nil, fmt.Errorf("malformed retained body json for %s: %w", handle, err)
	}
	return rows, nil
}

func (s *SQLRetainedBodyStore) DeleteRetainedRows(ctx context.Context, handle string) error {
	if s == nil || s.db == nil || handle == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM watch_query_retained_bodies WHERE handle = ?1`, handle)
	return err
}

// loadRetainedRows puts the rows kept beside env back into it. Rows past their
// lifetime are reported as expired; the fire is told without them.
func loadRetainedRows(ctx context.Context, retained RetainedBodyStore, env *DeliveryEnvelope) error {
	if env.RetainedBodyHandle == "" || len(env.Rows) > 0 {
		return nil
	}
	if retained == nil {
		return ErrRetainedStoreRequired
	}
	rows, err := retained.LoadRetainedRows(ctx, env.RetainedBodyHandle)
	switch {
	case errors.Is(err, ErrEvidenceExpired):
		env.EvidenceExpired, env.DeliveredCount = true, 0
	case err != nil:
		return err
	default:
		env.Rows, env.DeliveredCount = rows, len(rows)
	}
	env.RetainedBodyHandle = ""
	return nil
}
