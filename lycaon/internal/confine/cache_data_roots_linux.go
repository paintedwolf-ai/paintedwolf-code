//go:build linux && !android

package confine

import "os"

// Linux's data convention also holds installed tools and launchers, so only
// the cache convention is a default write root.
func platformCacheDataRoots(home string) []string {
	return []string{os.Getenv("XDG_CACHE_HOME"), homePath(home, ".cache")}
}
