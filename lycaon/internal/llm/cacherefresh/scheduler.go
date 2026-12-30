package cacherefresh

import (
	"context"
	"sync"
	"time"
)

func (m *Manager) dispatchDue(ctx context.Context, wg *sync.WaitGroup, activeMu *sync.Mutex, active map[agentKey]struct{}) {
	m.SweepExpiredHandoffs()
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	var dueKeys []agentKey
	now := m.now()
	activeMu.Lock()
	for key, st := range m.parks {
		if st.disabled || st.inFlight {
			continue
		}
		if _, busy := active[key]; busy {
			continue
		}
		expiry := st.lastRefreshStartedAt.Add(st.prefix.HistoryTTL)
		due := expiry.Add(-m.hooks.LeadTime)
		if !now.Before(due) {
			active[key] = struct{}{}
			dueKeys = append(dueKeys, key)
		}
	}
	activeMu.Unlock()
	m.mu.Unlock()

	for _, key := range dueKeys {
		if ctx.Err() != nil {
			activeMu.Lock()
			delete(active, key)
			activeMu.Unlock()
			continue
		}
		wg.Add(1)
		go func(k agentKey) {
			defer wg.Done()
			defer func() {
				activeMu.Lock()
				delete(active, k)
				activeMu.Unlock()
			}()
			m.Step(ctx, k.sessionID, k.agentID)
		}(key)
	}
}

// StartScheduler runs a background due-refresh loop driven by tickCh (or a real
// 5-second ticker when tickCh is nil) until ctx is canceled or Stop is called,
// exiting promptly even when tickCh is idle.
func (m *Manager) StartScheduler(ctx context.Context, tickCh <-chan time.Time) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		var activeMu sync.Mutex
		active := make(map[agentKey]struct{})
		defer func() {
			wg.Wait()
			close(done)
		}()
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
			case <-m.stopCh:
				return
			case _, ok := <-tickCh:
				if !ok {
					return
				}
				m.dispatchDue(ctx, &wg, &activeMu, active)
			}
		}
	}()
	return done
}
