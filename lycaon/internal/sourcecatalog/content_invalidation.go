package sourcecatalog

// invalidateContent advances preparation without treating eviction as a write.
func (c *TreeStores) invalidateContent(rootPath string) {
	c.mu.Lock()
	var stores []*indexStore
	for _, store := range c.trees {
		index, ok := store.(*indexStore)
		if !ok {
			continue
		}
		if _, relevant := treeChangesForKnownPlaces(rootPath, index.root.Path, c.places.known(index.root.Path), []string{"."}); relevant {
			stores = append(stores, index)
		}
	}
	c.mu.Unlock()
	for _, store := range stores {
		store.mu.Lock()
		store.invalidateContentLocked()
		store.mu.Unlock()
	}
}

func (s *indexStore) invalidateContentLocked() {
	for _, build := range s.content {
		build.invalidated = true
	}
}
