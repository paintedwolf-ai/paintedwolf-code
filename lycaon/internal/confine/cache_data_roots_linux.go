//go:build linux && !android

package confine

// Linux's data convention also holds installed tools and launchers, so only
// the cache convention is a default write root.
func platformCacheDataRoots(home string) []string {
	return cacheConventionRoots(home)
}
