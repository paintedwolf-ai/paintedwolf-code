package confine_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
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
