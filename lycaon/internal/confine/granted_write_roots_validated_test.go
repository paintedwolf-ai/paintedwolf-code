package confine_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every request validates its attached and granted roots at the confinement boundary.
func TestDefaultConfinementValidatesWriteRoots(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	testutil.RequireConfinement(t, confine.Available())

	// A sane request with only an attached root confines normally.
	if _, on := confine.DefaultConfinement(confine.Request{Roots: []string{"/proj"}}); !on {
		t.Fatal("a plain attached root must confine")
	}

	for _, path := range confine.KeyMaterialWritePaths() {
		if _, on := confine.DefaultConfinement(confine.Request{Roots: []string{"/proj", path}}); on {
			t.Errorf("a request with key material %q as an attached root must be refused", path)
		}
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
