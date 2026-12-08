package sourcecatalog

// CoverageChange is one root's file index coverage after its meaning changed:
// a pass started, the first readable or a final generation published, or a
// pass failed. Batches within a pass do not change it.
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
	status.Refreshing = s.refreshingLocked()
	return CoverageChange{ProjectID: s.projectID, RootID: s.root.ID, Status: status}
}

func (s *indexStore) notifyCoverage(change CoverageChange) {
	if s.stores == nil {
		return
	}
	if observe := s.stores.coverage.Load(); observe != nil {
		(*observe)(change)
	}
}

// notifyCurrentCoverage reports the store's coverage as it stands now.
func (s *indexStore) notifyCurrentCoverage() {
	s.mu.Lock()
	change := s.coverageLocked()
	s.mu.Unlock()
	s.notifyCoverage(change)
}
