package blobstore

import "github.com/lycaon/lycaon/internal/fspath"

// ReleaseRoot closes idle directory cursors and removes idle state entries
// owned by root or any subdirectory beneath it. Active leases, other roots,
// and live prune progress on active stores are preserved.
func ReleaseRoot(root string) {
	matcher := fspath.NewRootMatcher(root)
	if matcher.Empty() {
		return
	}
	storeStates.Lock()
	defer storeStates.Unlock()
	for key, state := range storeStates.byKey {
		if !matcher.Contains(state.root, state.canonicalRoot) {
			continue
		}
		if state.users != 0 {
			continue
		}
		state.mu.Lock()
		state.activeMu.Lock()
		active := len(state.active) != 0
		state.activeMu.Unlock()
		if !active {
			state.contentPrune.close()
			state.stagingPrune.close()
			delete(storeStates.byKey, key)
		}
		state.mu.Unlock()
	}
}
