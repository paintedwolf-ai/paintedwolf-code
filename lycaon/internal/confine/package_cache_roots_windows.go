//go:build windows

package confine

import (
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/fseffect"
)

func platformRoots(home string) platformRootLayout {
	return platformRootLayout{
		Cache: []string{os.Getenv("XDG_CACHE_HOME"), packageCacheHomePath(home, ".cache")},
		State: []string{os.Getenv("XDG_STATE_HOME"), packageCacheHomePath(home, ".local/state")},
		Data:  []string{os.Getenv("XDG_DATA_HOME"), packageCacheHomePath(home, ".local/share"), os.Getenv("LOCALAPPDATA"), os.Getenv("APPDATA")},
	}
}

func platformCacheDataRoots(home string) []string {
	layout := platformRoots(home)
	return slices.Concat(layout.Cache, layout.Data[:2], layout.State)
}

func preparePackageCacheDataRoots(Confinement, func(fseffect.Location, os.FileMode) (int, error)) error {
	return nil
}
