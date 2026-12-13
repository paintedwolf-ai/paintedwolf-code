//go:build darwin && !ios

package confine

import "os"

func platformCacheDataRoots(home string) []string {
	return append(cacheConventionRoots(home),
		os.Getenv("XDG_DATA_HOME"), homePath(home, ".local/share"),
		os.Getenv("XDG_STATE_HOME"), homePath(home, ".local/state"),
		homePath(home, "Library/Caches"),
	)
}
