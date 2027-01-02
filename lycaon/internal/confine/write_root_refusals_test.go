package confine_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every request validates write grants at the confinement boundary.
func TestDefaultConfinementValidatesGrantedWriteRoots(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	testutil.RequireConfinement(t, confine.Available())

	// A sane request with only an attached root confines normally.
	if _, on := confine.DefaultConfinement(confine.Request{Roots: []string{"/proj"}}); !on {
		t.Fatal("a plain attached root must confine")
	}

	// A reviewed ancestor confines normally and retains the state-tree write floor.
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "home dir", err)
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "fixture-state"))
	c, on := confine.DefaultConfinement(confine.Request{Roots: []string{"/proj"}, GrantedWriteRoots: []string{home}})
	if !on {
		t.Fatal("reviewed state ancestor failed to confine")
	}
	path := filepath.Join(home, ".config", "fixture-state", "approvals.yaml")
	if got := confine.BoundaryOf(c).Filesystem.Verdict(confine.AccessWrite, path); got.Allowed || got.Layer != confine.FloorControlPlane {
		t.Fatalf("state write floor after ancestor approval: %+v", got)
	}

	if _, on := confine.DefaultConfinement(confine.Request{
		Roots:             []string{"/proj"},
		GrantedWriteRoots: []string{"relative/not/absolute"},
	}); on {
		t.Fatal("a non-absolute granted write root must refuse confinement")
	}
}

func TestDefaultWriteRootsExcludeBlanketDataHome(t *testing.T) {
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "cfg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", "")
	t.Setenv("LYCAON_CONFIG_DIR", filepath.Join(home, ".config", "paintedwolf-test"))

	roots, err := confine.WriteRootsForBoundary(nil, nil, "")
	testutil.FailErr(t, "WriteRootsForBoundary", err)
	for _, forbidden := range []string{
		xdgData,
		filepath.Join(xdgData, "arbitrary-app"),
	} {
		if confine.PathWithinRoots(forbidden, roots) {
			t.Fatalf("default write roots unexpectedly granted %q (roots=%v)", forbidden, roots)
		}
	}
}

// TestWriteRootRefusalHoldsForEverySpelling checks aliases of protected roots.
func TestWriteRootRefusalHoldsForEverySpelling(t *testing.T) {
	km, err := detectionpack.BundledKeyMaterialPaths()
	testutil.FailErr(t, "bundled key material", err)
	confine.SetKeyMaterialSource(func() confine.KeyMaterial { return confine.KeyMaterial{Paths: km} })
	// Later tests in this binary rely on the floor TestMain installs.
	t.Cleanup(func() { confine.SetKeyMaterialSource(testKeyMaterial) })

	cs, err := detectionpack.BundledCredentialStorePaths()
	testutil.FailErr(t, "bundled credential stores", err)
	confine.SetCredentialStorePathsSource(func() []string { return cs })
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(nil) })

	home := t.TempDir()
	t.Setenv("HOME", home)
	configDir := filepath.Join(home, ".config", "paintedwolf")
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	for _, dir := range []string{configDir, filepath.Join(home, ".ssh"), filepath.Join(home, ".gnupg")} {
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(dir, 0o700))
	}
	resolvedConfigDir, err := configdir.UserConfigDir()
	testutil.FailErr(t, "user config dir", err)

	targets := []string{resolvedConfigDir, filepath.Join(home, ".ssh"), filepath.Join(home, ".gnupg")}
	checked := 0
	for _, target := range targets {
		if confine.ValidateGrantedWriteRoots([]string{target}, "") == nil {
			t.Errorf("protected target %q was not refused directly", target)
			continue
		}
		for name, alias := range testutil.AliasSpellings(t, target) {
			checked++
			if confine.ValidateGrantedWriteRoots([]string{alias}, "") == nil {
				t.Errorf("%s via %s: %q is refused but the same directory spelled %q is accepted",
					target, name, target, alias)
			}
		}
	}
	if checked == 0 {
		t.Fatal("checked 0 alias spellings of refused write roots")
	}
}
