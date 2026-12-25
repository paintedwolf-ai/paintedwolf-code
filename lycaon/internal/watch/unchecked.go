package watch

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"
)

// UncheckedCondition is a kind of condition that sees nothing now, because its
// folder cannot be checked.
type UncheckedCondition struct {
	Kind   string          `json:"kind"`
	Reason UncheckedReason `json:"reason"`
}

// uncheckedSources holds what the last check of each watched folder could not
// answer. The agent's view and the person's list both read it.
type uncheckedSources struct {
	mu      sync.Mutex
	watches map[string]*uncheckedWatch
}

type uncheckedWatch struct {
	reasons map[string]UncheckedReason
	// told is what the watch's last event said.
	told []UncheckedCondition
}

// note keeps the answer of one check for each kind of condition it was for.
func (u *uncheckedSources) note(reg Registration, err error) {
	if reg.WatchID == "" {
		return
	}
	var unchecked *SourceUncheckedError
	failed := errors.As(err, &unchecked)
	if err != nil && !failed {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	watch := u.watches[reg.WatchID]
	if watch == nil {
		if !failed {
			return
		}
		watch = &uncheckedWatch{reasons: map[string]UncheckedReason{}}
		if u.watches == nil {
			u.watches = map[string]*uncheckedWatch{}
		}
		u.watches[reg.WatchID] = watch
	}
	for _, c := range reg.Conditions {
		switch {
		case !conditionNeedsRootGrant(c.Kind):
		case failed:
			watch.reasons[c.Kind] = unchecked.Reason
		default:
			delete(watch.reasons, c.Kind)
		}
	}
}

// of lists the unchecked conditions of a watch, by kind.
func (u *uncheckedSources) of(watchID string) []UncheckedCondition {
	u.mu.Lock()
	defer u.mu.Unlock()
	watch := u.watches[watchID]
	if watch == nil {
		return nil
	}
	var list []UncheckedCondition
	for _, kind := range slices.Sorted(maps.Keys(watch.reasons)) {
		list = append(list, UncheckedCondition{Kind: kind, Reason: watch.reasons[kind]})
	}
	return list
}

func (u *uncheckedSources) watchIDs() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Sorted(maps.Keys(u.watches))
}

func (u *uncheckedSources) wasTold(watchID string, now []UncheckedCondition) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	watch := u.watches[watchID]
	return watch == nil || slices.Equal(watch.told, now)
}

func (u *uncheckedSources) setTold(watchID string, told []UncheckedCondition) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if watch := u.watches[watchID]; watch != nil {
		watch.told = told
	}
}

// forget drops a watch, unless keepFailing is set and a check still fails.
func (u *uncheckedSources) forget(watchID string, keepFailing bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if watch := u.watches[watchID]; watch != nil && (!keepFailing || len(watch.reasons) == 0 && len(watch.told) == 0) {
		delete(u.watches, watchID)
	}
}

// recheckSources asks again for every folder that could not be checked, and
// tells the lists that show the watch what has changed.
func recheckSources(ctx context.Context, s *Store) {
	for _, watchID := range s.unchecked.watchIDs() {
		if err := recheckSource(ctx, s, watchID); err != nil {
			slog.WarnContext(ctx, "the state of a watched folder is told with a later pass", "watch_id", watchID, "error", err)
		}
	}
}

func recheckSource(ctx context.Context, s *Store, watchID string) error {
	reg, err := loadRegistrationByIDTx(ctx, s.db, watchID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !reg.Lifecycle.State.IsWatching() {
		s.unchecked.forget(watchID, false)
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := everyCondition(reg, matchAuthority(ctx, s, reg)); err != nil {
		return err
	}
	now := s.unchecked.of(watchID)
	if !s.unchecked.wasTold(watchID, now) {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		NotifyEvents(s)
		s.unchecked.setTold(watchID, now)
	}
	s.unchecked.forget(watchID, true)
	return nil
}
