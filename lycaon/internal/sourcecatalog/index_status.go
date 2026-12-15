package sourcecatalog

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
)

// PeekIndexStatus observes the current in-memory generation without admitting
// a store, joining a gate, or waiting for a publisher. An empty status with ok
// means there is no store. A busy or fenced catalog cannot certify a generation.
func (c *TreeStores) PeekIndexStatus(ctx context.Context, projectID string, root Root) (TreeStatus, bool) {
	roots, err := cleanRoots([]Root{root})
	if err != nil || ctx.Err() != nil || !c.treeLifecycle.TryRLock() {
		return TreeStatus{}, false
	}
	defer c.treeLifecycle.RUnlock()
	root = roots[0]
	if c.fenced[rootBinding{projectID, root.Path}] > 0 || !c.mu.TryLock() {
		return TreeStatus{}, false
	}
	s, _ := c.trees["index\x00"+rootKey(projectID, root)].(*indexStore)
	c.mu.Unlock()
	if s == nil {
		return TreeStatus{}, true
	}
	if !s.mu.TryLock() {
		return TreeStatus{}, false
	}
	defer s.mu.Unlock()
	if s.retired || s.pins.drained || s.root.watchRoot() != root.watchRoot() {
		return TreeStatus{}, false
	}
	status := s.status
	status.Instance = s.instance
	// The background opener checks watch health. An old observation can
	// only be refreshed by that opener, never by a foreground filesystem probe.
	status.Refreshing = s.refreshingLocked() || !s.epochProbe.TryCurrent(s.epoch) ||
		time.Since(status.ValidatedAt) > repochange.CoverageRevalidationInterval &&
			time.Since(s.coverageChecked) > repochange.CoverageRevalidationInterval
	return status, true
}
