package toolchain

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEveryResidualEntryStatesWhyItCannotMove(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var residuals int
	for _, tc := range All() {
		for _, r := range tc.Residual {
			residuals++
			if strings.TrimSpace(r.Reason) == "" {
				t.Errorf("%s residual %s has no reason", tc.ID, r.Path)
			}
			root, ok := r.Root()
			if !r.Base.Declared() || !ok || !filepath.IsAbs(root) || filepath.IsAbs(r.Path) {
				t.Errorf("%s residual %s does not resolve below its base %s: %q", tc.ID, r.Path, r.Base, root)
			}
		}
	}
	if residuals == 0 || len(ResidualRoots()) != residuals {
		t.Fatalf("residual roots %v, want one per declared entry (%d)", ResidualRoots(), residuals)
	}
	if _, ok := (Residual{Base: "undeclared", Path: "x"}).Root(); ok {
		t.Fatal("an undeclared base resolved")
	}
}

func TestEveryIDResolvesToItsEntry(t *testing.T) {
	for _, tc := range All() {
		if got := Get(tc.ID); got.ID != tc.ID || got.VersionProbe.Executable == "" {
			t.Errorf("Get(%s) = %+v", tc.ID, got)
		}
	}
	if got := Get("undeclared"); got.ID != "" {
		t.Fatalf("an undeclared id resolved to %+v", got)
	}
}

// Cache variables point below an absolute cache directory and are left out
// without one; opt-outs always apply.
func TestEnvironmentFollowsTheCacheDirectory(t *testing.T) {
	cache := t.TempDir()
	with, without := Environment(cache, nil), Environment("relative", nil)
	for _, tc := range All() {
		for _, v := range tc.CacheEnvironment {
			entry := v.Name + "=" + filepath.Join(cache, v.Value)
			if !slices.Contains(with, entry) || slices.ContainsFunc(without, func(e string) bool { return strings.HasPrefix(e, v.Name+"=") }) {
				t.Errorf("cache variable %s: with %v, without %v", v.Name, with, without)
			}
		}
		for _, v := range tc.OptOutEnvironment {
			if !slices.Contains(with, v.Name+"="+v.Value) || !slices.Contains(without, v.Name+"="+v.Value) {
				t.Errorf("opt-out %s missing: with %v, without %v", v.Name, with, without)
			}
		}
	}
}

// A configured cache variable keeps its own value with or without a cache
// directory; unconfigured cache variables and opt-outs are unchanged.
func TestEnvironmentKeepsConfiguredCacheVariables(t *testing.T) {
	cache := t.TempDir()
	var names []string
	for _, tc := range All() {
		for _, v := range tc.CacheEnvironment {
			names = append(names, v.Name)
		}
	}
	if len(names) == 0 {
		t.Fatal("catalog declares no cache variables")
	}
	for i, name := range names {
		own := filepath.Join(cache, "own", name)
		configured := func(n string) (string, bool) { return own, n == name }
		for _, dir := range []string{cache, "relative"} {
			got := Environment(dir, configured)
			if !slices.Contains(got, name+"="+own) {
				t.Errorf("%s with cache %q: configured value missing from %v", name, dir, got)
			}
			if n := len(slices.DeleteFunc(slices.Clone(got), func(e string) bool { return !strings.HasPrefix(e, name+"=") })); n != 1 {
				t.Errorf("%s with cache %q: %d entries, want 1", name, dir, n)
			}
			plain := Environment(dir, nil)
			for j, other := range names {
				if j == i {
					continue
				}
				for _, e := range plain {
					if strings.HasPrefix(e, other+"=") && !slices.Contains(got, e) {
						t.Errorf("configuring %s changed %s: %v", name, other, got)
					}
				}
			}
		}
	}
}

func TestProbeVersionNeedsTheDeclaredPattern(t *testing.T) {
	for _, tc := range All() {
		if got := tc.VersionProbe.Version("no version here"); got != "" {
			t.Errorf("%s read a version from unrelated output: %q", tc.ID, got)
		}
	}
	if got := (Probe{Executable: "x", Pattern: "("}).Version("1.0"); got != "" {
		t.Fatalf("an invalid pattern produced %q", got)
	}
}
