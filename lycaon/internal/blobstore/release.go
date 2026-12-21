package blobstore

import (
	"os"
	"path/filepath"
	"strings"
)

// ReleaseRoot closes idle directory cursors and removes idle state entries
// owned by root or any subdirectory beneath it. Active leases, other roots,
// and live prune progress on active stores are preserved.
func ReleaseRoot(root string) {
	roots := normalizedReleaseRoots(root)
	if len(roots) == 0 {
		return
	}
	storeStates.Lock()
	defer storeStates.Unlock()
	for key, state := range storeStates.byKey {
		keyRoot, _, ok := strings.Cut(key, "\x00")
		if !ok || !matchesAnyReleaseRoot(keyRoot, roots) {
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

func normalizedReleaseRoots(root string) []string {
	trimmed := strings.TrimSpace(root)
	if trimmed == "" {
		return nil
	}
	clean := filepath.Clean(trimmed)
	if clean == "." {
		return nil
	}
	roots := []string{clean}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		resolved = filepath.Clean(resolved)
		if resolved != "" && resolved != "." && resolved != clean {
			roots = append(roots, resolved)
		}
	}
	return roots
}

func matchesAnyReleaseRoot(candidate string, roots []string) bool {
	candClean := filepath.Clean(strings.TrimSpace(candidate))
	if candClean == "" || candClean == "." {
		return false
	}
	for _, root := range roots {
		if pathWithinRoot(candClean, root) {
			return true
		}
	}
	if resolved, err := filepath.EvalSymlinks(candClean); err == nil {
		resolved = filepath.Clean(resolved)
		if resolved != "" && resolved != "." && resolved != candClean {
			for _, root := range roots {
				if pathWithinRoot(resolved, root) {
					return true
				}
			}
		}
	}
	return false
}

func pathWithinRoot(candidate, root string) bool {
	if candidate == root {
		return true
	}
	sep := string(os.PathSeparator)
	if strings.HasSuffix(root, sep) {
		return strings.HasPrefix(candidate, root)
	}
	return strings.HasPrefix(candidate, root+sep)
}
