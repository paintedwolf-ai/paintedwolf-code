package confine

import (
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolchain"
)

func cacheRootFixture(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("home", home)
	for name, relative := range map[string]string{
		"XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "XDG_STATE_HOME": "state",
		"XDG_CONFIG_HOME": "config", "APPDATA": "config", "LYCAON_SANDBOX_WRITE_ROOTS": "granted",
	} {
		t.Setenv(name, filepath.Join(home, relative))
	}
	return home
}

func assertCacheRootSet(t *testing.T, home string, conventions []string) {
	t.Helper()
	want := slices.Concat(conventions, toolchain.ResidualRoots(), []string{fspath.CanonicalPath(filepath.Join(home, "granted"))})
	got := standardCacheDataRoots()
	if !slices.Equal(got, want) {
		t.Errorf("default root set:\n got %q\nwant %q", got, want)
	}
}

// The fixture exercises cache authority outside the machine temp floor.
func privateCacheFixture(t *testing.T) string {
	t.Helper()
	account, err := user.Current()
	testutil.FailErr(t, "locate account home", err)
	dir, err := os.MkdirTemp(account.HomeDir, ".pw-cache-test-") //nolint:usetesting // Cache must lie outside shared temp.
	testutil.FailErr(t, "create cache fixture", err)
	t.Cleanup(func() { testutil.FailErr(t, "remove cache fixture", os.RemoveAll(dir)) })
	return dir
}

func TestSharedTempCacheOverlap(t *testing.T) {
	cache := privateCacheFixture(t)
	temp := filepath.Join(cache, "temporary")
	nestedCache := filepath.Join(temp, "nested-cache")
	attached := filepath.Join(temp, "attached")
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", nestedCache)
	t.Setenv("TMPDIR", temp)
	rules, err := filesystemRules(Confinement{Roots: []string{attached}})
	testutil.FailErr(t, "compile cache rules", err)
	for _, path := range []string{filepath.Join(temp, "out"), filepath.Join(nestedCache, ".cargo", "registry", "index")} {
		if got := rules.Verdict(AccessWrite, path); got.Layer != FloorOutsideWriteRoots {
			t.Fatalf("cache overlap at %s: %+v", path, got)
		}
	}
	for _, path := range []string{filepath.Join(cache, "index"), filepath.Join(attached, "out")} {
		if got := rules.Verdict(AccessWrite, path); !got.Allowed {
			t.Errorf("write refused at %s: %+v", path, got)
		}
	}
}

func TestCatalogCacheAuthority(t *testing.T) {
	home := privateCacheFixture(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("home", home)
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", "")
	data := filepath.Join(home, "data")
	fallback := filepath.Join(home, ".local", "share")
	cache := filepath.Join(home, "cache")
	for _, root := range []string{data, fallback, cache} {
		testutil.FailErr(t, "create convention", os.MkdirAll(root, 0o700))
	}
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	for _, configured := range []string{data, ""} {
		t.Setenv("XDG_DATA_HOME", configured)
		rules, err := filesystemRules(Confinement{Roots: []string{t.TempDir()}})
		testutil.FailErr(t, "compile cache authority", err)
		for _, dir := range []string{data, fallback} {
			if got := rules.Verdict(AccessWrite, filepath.Join(dir, "launcher")); got.Layer != FloorOutsideWriteRoots {
				t.Fatalf("data convention %q: %+v", dir, got)
			}
		}
		root := CacheConventionDir()
		if root != cache {
			t.Fatalf("cache root = %q, want %q", root, cache)
		}
		env := map[string]string{}
		for _, entry := range toolchain.Environment(root, nil) {
			key, value, _ := strings.Cut(entry, "=")
			env[key] = value
		}
		checked := 0
		for _, tc := range toolchain.All() {
			for _, variable := range tc.CacheEnvironment {
				path := env[variable.Name]
				if !fspath.PathStrictlyUnder(path, root) || !rules.Verdict(AccessWrite, path).Allowed {
					t.Errorf("%s cache %s = %q outside writable cache %q", tc.ID, variable.Name, path, root)
				}
				checked++
			}
		}
		if checked == 0 {
			t.Fatal("no catalog cache was exercised")
		}
	}
}
