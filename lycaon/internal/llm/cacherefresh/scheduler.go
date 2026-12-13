package cacherefresh

import (
	"context"
	"time"
)

// RunDue sweeps expired handoffs and dispatches one refresh for every active
// parked agent whose conservative deadline is currently due.
func (m *Manager) RunDue(ctx context.Context) []RefreshOutcome {
	m.SweepExpiredHandoffs()
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return nil
	}
	var dueKeys []agentKey
	now := m.now()
	for key, st := range m.parks {
		if st.disabled || st.inFlight {
			continue
		}
		expiry := st.lastRefreshStartedAt.Add(st.prefix.HistoryTTL)
		due := expiry.Add(-m.hooks.LeadTime)
		if !now.Before(due) {
			dueKeys = append(dueKeys, key)
		}
	}
	m.mu.Unlock()

	var outcomes []RefreshOutcome
	for _, key := range dueKeys {
		if ctx.Err() != nil {
			break
		}
		outcomes = append(outcomes, m.Step(ctx, key.sessionID, key.agentID))
	}
	return outcomes
}

// StartScheduler runs a background due-refresh loop driven by tickCh (or a real
// 5-second ticker when tickCh is nil) until ctx is canceled or Stop is called.
func (m *Manager) StartScheduler(ctx context.Context, tickCh <-chan time.Time) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		var ticker *time.Ticker
		if tickCh == nil {
			ticker = time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			tickCh = ticker.C
		}
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-tickCh:
				if !ok {
					return
				}
				m.mu.Lock()
				stopped := m.stopped
				m.mu.Unlock()
				if stopped {
					return
				}
				m.RunDue(ctx)
			}
		}
	}()
	return done
}
