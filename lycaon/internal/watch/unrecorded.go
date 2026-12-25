package watch

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
)

// Happening is something that watches are told of. Record reads the facts it
// needs each time, so of several with one key the last stands for all.
type Happening struct {
	Key string
	// Session, when set, takes its happenings in order.
	Session string
	Record  func(context.Context) error
}

// unrecorded holds what happened while the store could not take it, oldest first.
type unrecorded struct {
	mu     sync.Mutex
	held   []*Happening
	asking bool
}

// RecordOrHold records something that happened. What the store cannot take is
// held until AskAgain, and so is what follows it in the same session.
func (s *Store) RecordOrHold(ctx context.Context, h Happening) {
	if s.unrecorded.follow(h) {
		return
	}
	if err := h.Record(ctx); err != nil {
		slog.WarnContext(ctx, "a watched event is held until the store takes it", "event", h.Key, "session_id", h.Session, "error", err)
		s.unrecorded.hold(h)
	}
}

// AskAgain records every held event the store takes now, and ends the waits
// whose matches can be told now.
func (s *Store) AskAgain(ctx context.Context) {
	if !s.Configured() || !s.unrecorded.begin() {
		return
	}
	defer s.unrecorded.end()
	recordHeld(ctx, s)
	if err := settleWaitsWithMatches(ctx, s); err != nil {
		slog.DebugContext(ctx, "waits with matches are asked for again with the next pass", "error", err)
	}
}

// settleWaitsWithMatches ends each wait that a pending match was held back from
// because its folder could not be checked.
func settleWaitsWithMatches(ctx context.Context, s *Store) error {
	leases, err := waitsWithMatches(ctx, s)
	if err != nil {
		return err
	}
	var failed []error
	for _, leaseID := range leases {
		failed = append(failed, settleDueLease(ctx, s, leaseID, s.clock.Now()))
	}
	return errors.Join(failed...)
}

func waitsWithMatches(ctx context.Context, s *Store) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT wl.id FROM wait_leases wl
		JOIN watch_wait_selections wws ON wws.lease_id = wl.id
		JOIN watch_matches wm ON wm.watch_id = wws.watch_id AND wm.reservation_state = 'pending'
		WHERE wl.status = 'armed'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var leases []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		leases = append(leases, id)
	}
	return leases, rows.Err()
}

func recordHeld(ctx context.Context, s *Store) {
	tried, waits := map[string]*Happening{}, map[string]bool{}
	for {
		h := s.unrecorded.next(tried, waits)
		if h == nil {
			return
		}
		tried[h.Key] = h
		err := h.Record(ctx)
		if err == nil {
			s.unrecorded.drop(h)
			continue
		}
		// Damage does not pass with the store's failure, so nothing waits for it.
		if h.Session != "" && !db.IsDamaged(err) {
			waits[h.Session] = true
		}
	}
}

func (u *unrecorded) begin() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.asking {
		return false
	}
	u.asking = true
	return true
}

func (u *unrecorded) end() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.asking = false
}

// follow holds h behind what its session already waits for.
func (u *unrecorded) follow(h Happening) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if h.Session == "" || !slices.ContainsFunc(u.held, func(held *Happening) bool { return held.Session == h.Session }) {
		return false
	}
	u.put(h)
	return true
}

func (u *unrecorded) hold(h Happening) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.put(h)
}

// put replaces the held event with the same key, in its place.
func (u *unrecorded) put(h Happening) {
	if at := slices.IndexFunc(u.held, func(held *Happening) bool { return held.Key == h.Key }); at >= 0 {
		u.held[at] = &h
		return
	}
	u.held = append(u.held, &h)
}

// drop removes h unless something newer has taken its place.
func (u *unrecorded) drop(h *Happening) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.held = slices.DeleteFunc(u.held, func(held *Happening) bool { return held == h })
}

// next is the oldest held event that this pass has not tried and may try. One
// that happened again since it was tried waits for the next pass, with all that
// follows it in its session.
func (u *unrecorded) next(tried map[string]*Happening, waits map[string]bool) *Happening {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, h := range u.held {
		if waits[h.Session] {
			continue
		}
		before, again := tried[h.Key]
		if !again {
			return h
		}
		if before != h && h.Session != "" {
			waits[h.Session] = true
		}
	}
	return nil
}
