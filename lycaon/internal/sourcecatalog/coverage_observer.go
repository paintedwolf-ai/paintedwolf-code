package sourcecatalog

import "context"

// CoverageChange is one root's file index coverage after its meaning changed:
// a pass started, the first readable or a final generation published, a pass
// failed, or a change a reader was told of finished its delivery. Batches within
// a pass do not change it.
type CoverageChange struct {
	ProjectID string
	RootID    string
	// Status is what OpenIndex would report at the change.
	Status TreeStatus
}

// ObserveCoverage installs the catalog's coverage observer and returns its
// removal. The observer runs on discovery goroutines and must not block.
func (c *TreeStores) ObserveCoverage(observe func(CoverageChange)) func() {
	registered := &observe
	c.coverage.Store(registered)
	return func() { c.coverage.CompareAndSwap(registered, nil) }
}

// coverageLocked snapshots coverage as openStore reports it.
func (s *storeCore) coverageLocked() CoverageChange {
	status := s.status
	status.Instance = s.instance
	status.Refreshing = s.awaitingLocked() || s.refreshingLocked()
	return CoverageChange{ProjectID: s.projectID, RootID: s.root.ID, Status: status}
}

func (c *TreeStores) notifyCoverage(change CoverageChange) {
	if c == nil {
		return
	}
	if observe := c.coverage.Load(); observe != nil {
		(*observe)(change)
	}
}

// WaitIndexIdle waits until every in-flight tree index build currently
// registered in c.trees (including any completion or failure coverage
// notification) has finished without canceling or sealing any store.
// Stores already removed from c.trees by root retirement are drained by the
// retiring operation rather than discovered by a later WaitIndexIdle call.
func (c *TreeStores) WaitIndexIdle(ctx context.Context) error {
	return c.waitIndexIdle(ctx, nil)
}

func (c *TreeStores) waitIndexIdle(ctx context.Context, onWait func()) error {
	if c == nil {
		return nil
	}
	for {
		c.mu.Lock()
		stores := make([]projectionStore, 0, len(c.trees))
		for _, s := range c.trees {
			stores = append(stores, s)
		}
		c.mu.Unlock()
		var pending []<-chan struct{}
		for _, s := range stores {
			core := s.core()
			core.mu.Lock()
			if core.building && core.done != nil {
				pending = append(pending, core.done)
			}
			core.mu.Unlock()
		}
		if len(pending) == 0 {
			return ctx.Err()
		}
		if onWait != nil {
			onWait()
		}
		for _, done := range pending {
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}
