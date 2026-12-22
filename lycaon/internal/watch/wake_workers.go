package watch

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

const wakeConcurrency = 4

type wakeWorkers struct {
	mu        sync.Mutex
	queue     chan string
	scheduled map[string]bool
	running   map[string]bool
}

func newWakeWorkers() wakeWorkers {
	return wakeWorkers{queue: make(chan string, 64), scheduled: map[string]bool{}, running: map[string]bool{}}
}

func (w *wakeWorkers) begin(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.running[id] {
		return false
	}
	w.running[id] = true
	return true
}

func (w *wakeWorkers) finish(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.running, id)
}

// OfferAmbientWake coalesces by session. Overflow leaves demand in SQLite.
func (s *Store) OfferAmbientWake(id string) {
	if !s.Configured() || id == "" {
		return
	}
	s.mu.RLock()
	enabled := s.wakeGate.DispatchTurn != nil
	s.mu.RUnlock()
	if !enabled {
		return
	}
	w := &s.wakes
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.scheduled[id] {
		return
	}
	select {
	case w.queue <- id:
		w.scheduled[id] = true
	default:
		s.heap.Upsert(KindTimerTick, "wake-retry:"+id, s.clock.Now().Add(time.Second))
	}
}

// RunAmbientWakes owns the bounded worker pool until cancellation and drain.
func (s *Store) RunAmbientWakes(ctx context.Context) {
	var workers sync.WaitGroup
	for range wakeConcurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case id := <-s.wakes.queue:
					if ctx.Err() != nil {
						return
					}
					s.runWake(ctx, id)
				}
			}
		}()
	}
	workers.Wait()
}

func (s *Store) runWake(ctx context.Context, id string) {
	admitted, err := s.TriggerAmbientWake(ctx, id)
	s.wakes.mu.Lock()
	delete(s.wakes.scheduled, id)
	s.wakes.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	// A match may arrive after the reservation, during a held workflow, or
	// while the model runs. Check durable demand after clearing the queue bit.
	var due string
	scanErr := s.db.QueryRowContext(ctx, `SELECT COALESCE(ss.wake_retry_due_at,'')
 FROM watch_session_state ss WHERE ss.session_id=? AND ss.stopped_at IS NULL
 AND EXISTS(SELECT 1 FROM watch_matches m JOIN watch_registrations r ON r.watch_id=m.watch_id
 WHERE r.session_id=ss.session_id AND r.owner_kind='session' AND r.delivery='wake'
 AND m.reservation_state IN ('pending','reserved'))`, id).Scan(&due)
	if errors.Is(scanErr, sql.ErrNoRows) {
		return
	}
	retryAt, _ := time.Parse(time.RFC3339Nano, due)
	now := s.clock.Now()
	if !retryAt.After(now) {
		retryAt = now
		if !admitted || err != nil || scanErr != nil {
			retryAt = now.Add(5 * time.Second)
		}
	}
	s.heap.Upsert(KindTimerTick, "wake-retry:"+id, retryAt)
}
