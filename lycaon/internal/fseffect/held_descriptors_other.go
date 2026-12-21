//go:build !darwin && !linux

package fseffect

// ReleaseCachedParents is a no-op on platforms without a Unix parent descriptor cache.
func ReleaseCachedParents(string) {}
