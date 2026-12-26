package confine_test

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWriteRootsForBoundaryMatchesBoundaryOf(t *testing.T) {
	proj := t.TempDir()
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", "/opt/customcache-1451")
	roots, err := confine.WriteRootsForBoundary([]string{proj}, nil, "")
	testutil.FailErr(t, "admit write roots", err)
	c := confine.Confinement{Roots: []string{proj}}
	boundary := confine.BoundaryOf(&c)
	for _, r := range roots {
		if !slices.Contains(boundary.WriteRoots, r) {
			t.Fatalf("write root %q missing from BoundaryOf.WriteRoots: %v", r, boundary.WriteRoots)
		}
	}
	if !slices.Contains(boundary.WriteRoots, "/opt/customcache-1451") {
		t.Fatalf("LYCAON_SANDBOX_WRITE_ROOTS extra missing from BoundaryOf.WriteRoots: %v", boundary.WriteRoots)
	}
	if v := boundary.Filesystem.Verdict(confine.AccessWrite, filepath.Join(proj, "probe")); !v.Allowed {
		t.Fatalf("project root refused by Verdict: %+v", v)
	}
	if v := boundary.Filesystem.Verdict(confine.AccessWrite, "/opt/customcache-1451/probe"); !v.Allowed {
		t.Fatalf("LYCAON_SANDBOX_WRITE_ROOTS extra refused by Verdict: %+v", v)
	}
}

func TestPathWithinRootsSymlinkParity(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", "/opt/paintedwolf-fixture-state")
	proj := t.TempDir()
	roots, err := confine.WriteRootsForBoundary([]string{proj}, nil, "")
	testutil.FailErr(t, "admit write roots", err)
	tmpProbe := filepath.Join(os.TempDir(), "lycaon-1451-probe")
	if confine.PathWithinRoots(tmpProbe, roots) {
		t.Fatalf("os.TempDir child must be outside write roots: path=%q roots=%v", tmpProbe, roots)
	}
	if runtime.GOOS == "darwin" {
		if confine.PathWithinRoots("/tmp/lycaon-1451-probe", roots) {
			t.Fatalf("darwin /tmp must resolve outside write roots (seatbelt parity): roots=%v", roots)
		}
	}
	if confine.PathWithinRoots("/etc/hosts", roots) {
		t.Fatal("/etc/hosts must not be inside default write roots")
	}
}

func TestExplicitFilesystemRootKeepsTheStateFloor(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	t.Setenv("LYCAON_CONFIG_DIR", state)
	root := string(filepath.Separator)
	c := confine.Confinement{GrantedWriteRoots: []string{root}}
	boundary := confine.BoundaryOf(&c)
	if !boundary.Applied || !confine.PathWithinRoots(state, boundary.WriteRoots) {
		t.Fatalf("explicit filesystem root was not applied: %+v", boundary)
	}
	if got := boundary.Filesystem.Verdict(confine.AccessWrite, filepath.Join(state, "approvals.yaml")); got.Allowed || got.Layer != confine.FloorControlPlane {
		t.Fatalf("filesystem root bypassed the state floor: %+v", got)
	}
}
