//go:build linux && !android

package confine

import (
	"path/filepath"
	"testing"
)

func TestStandardCacheDataRootsLinux(t *testing.T) {
	home := cacheRootFixture(t)
	for _, data := range []string{"", filepath.Join(home, "data"), "relative-data"} {
		t.Run(data, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", data)
			assertCacheRootSet(t, home, filepath.Join(home, "config"), []string{
				filepath.Join(home, "cache"), filepath.Join(home, ".cache"),
			})
		})
	}
	t.Run("unset cache convention", func(t *testing.T) {
		t.Setenv("XDG_CACHE_HOME", "")
		assertCacheRootSet(t, home, filepath.Join(home, "config"), []string{filepath.Join(home, ".cache")})
	})
}
