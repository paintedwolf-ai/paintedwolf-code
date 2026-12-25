package sourcecatalog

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
