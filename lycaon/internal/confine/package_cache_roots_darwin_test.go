//go:build darwin && !ios

package confine

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStandardCacheDataRootsDarwin(t *testing.T) {
	home := cacheRootFixture(t)
	configuredData := filepath.Join(home, "data")
	assertCacheRootSet(t, home, filepath.Join(home, "Library/Application Support"), []string{
		filepath.Join(home, "cache"), filepath.Join(home, ".cache"),
		filepath.Join(configuredData, "pnpm/store"),
		filepath.Join(configuredData, "NuGet/http-cache"),
		filepath.Join(configuredData, "NuGet/plugin-cache"),
		filepath.Join(home, "state"), filepath.Join(home, ".local/state"),
		filepath.Join(home, "Library/Caches"),
	})
	for _, unset := range []string{"", "relative-data"} {
		t.Run("no inferred data fallback "+unset, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", "")
			t.Setenv("XDG_DATA_HOME", unset)
			t.Setenv("XDG_STATE_HOME", "")
			assertCacheRootSet(t, home, filepath.Join(home, "Library/Application Support"), []string{
				filepath.Join(home, ".cache"),
				filepath.Join(home, ".local/state"),
				filepath.Join(home, "Library/Caches"),
			})
		})
	}
	testutil.FailErr(t, "prepare platform caches", preparePackageCacheDataRoots(Confinement{}, func(fseffect.Location, os.FileMode) (int, error) {
		t.Error("platform cache preparation attempted a filesystem effect")
		return 0, nil
	}))
}
