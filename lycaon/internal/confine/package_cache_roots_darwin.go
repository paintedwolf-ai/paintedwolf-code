//go:build darwin && !ios

package confine

import (
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/fseffect"
)

func platformRoots(home string) platformRootLayout {
	return platformRootLayout{
		Cache: []string{os.Getenv("XDG_CACHE_HOME"), packageCacheHomePath(home, ".cache"), packageCacheHomePath(home, "Library/Caches")},
		State: []string{os.Getenv("XDG_STATE_HOME"), packageCacheHomePath(home, ".local/state")},
	}
}

func platformPackageCacheDataRoots(string) []string {
	return packageCacheDataRootsUnder(os.Getenv("XDG_DATA_HOME"))
}

func platformCacheDataRoots(home string) []string {
	layout := platformRoots(home)
	return slices.Concat(layout.Cache[:2], platformPackageCacheDataRoots(home), layout.State, layout.Cache[2:])
}

func preparePackageCacheDataRoots(Confinement, func(fseffect.Location, os.FileMode) (int, error)) error {
	return nil
}
