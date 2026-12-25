package confine_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Toolchain caches go below the first cache convention root that exists
// outside shared temp: a missing root grants nothing, and shared temp closes
// cache writes.
func TestCacheConventionDirIsTheFirstWritableRoot(t *testing.T) {
	home := outsideTemporaryWriteRoots(t)
	t.Setenv("HOME", home)
	dotCache := filepath.Join(home, ".cache")
	inTemp := filepath.Join(t.TempDir(), "cache")
	testutil.FailErr(t, "create a cache root in shared temp", os.Mkdir(inTemp, 0o700))
	t.Setenv("XDG_CACHE_HOME", inTemp)
	if got := confine.CacheConventionDir(); got != "" {
		t.Fatalf("only a shared-temp root exists, got %q", got)
	}
	testutil.FailErr(t, "create ~/.cache", os.Mkdir(dotCache, 0o700))
	if got := confine.CacheConventionDir(); got != dotCache {
		t.Fatalf("~/.cache exists outside shared temp, got %q", got)
	}
	xdg := filepath.Join(home, "xdg-cache")
	t.Setenv("XDG_CACHE_HOME", xdg)
	if got := confine.CacheConventionDir(); got != dotCache {
		t.Fatalf("XDG_CACHE_HOME is missing, got %q", got)
	}
	testutil.FailErr(t, "create XDG_CACHE_HOME", os.Mkdir(xdg, 0o700))
	if got := confine.CacheConventionDir(); got != xdg {
		t.Fatalf("both exist, got %q want %q", got, xdg)
	}
}
