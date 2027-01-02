package confine_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWriteRootsForBoundaryMatchesBuildSeatbeltProfile(t *testing.T) {
	proj := t.TempDir()
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", "/opt/customcache-1451")
	roots, err := confine.WriteRootsForBoundary([]string{proj}, nil, "")
	testutil.FailErr(t, "admit write roots", err)
	profile, err := confine.BuildSeatbeltProfile(confine.Confinement{Roots: []string{proj}})
	testutil.FailErr(t, "BuildSeatbeltProfile", err)
	// Scoped to the write-allow block: a root that appears only in a deny block is not
	// a write root, and an unscoped Contains cannot tell the two apart.
	allowWrite, _ := profileBlock(t, profile, blockAllowWrite, 0)
	for _, r := range roots {
		assertBlockCoversPath(t, allowWrite, r, "write-root allow")
	}
	assertBlockCoversPath(t, allowWrite, "/opt/customcache-1451", "LYCAON_SANDBOX_WRITE_ROOTS extra")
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

// Every listed access is one the kernel boundary for the same request allows,
// every directory opened for writing is listed, and a path the boundary was
// opened for and still refuses to read is absent.
func TestSandboxRootsMatchTheBoundary(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	admissiontest.Enable(t)
	dir := func() string { return fspath.CanonicalPath(t.TempDir()) }
	project, granted, read, denied, operator, state := dir(), dir(), dir(), dir(), dir(), dir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", operator)
	for _, tc := range []struct {
		name   string
		req    confine.Request
		closed string
	}{
		{"plain", confine.Request{Roots: []string{project}}, ""},
		{"granted", confine.Request{Roots: []string{project}, GrantedWriteRoots: []string{granted}, GrantedReadRoots: []string{read}}, ""},
		{"grant reopens a denial", confine.Request{Roots: []string{project}, GrantedReadRoots: []string{denied}, ReadDenyPaths: []string{denied}}, ""},
		{"attached and denied", confine.Request{Roots: []string{project, denied}, ReadDenyPaths: []string{denied}}, denied},
		{"granted control data", confine.Request{Roots: []string{project}, GrantedReadRoots: []string{state}}, state},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots, ok := confine.SandboxRoots(tc.req)
			c, confined := confine.DefaultConfinement(tc.req)
			if !ok || !confined {
				t.Fatal("no boundary")
			}
			boundary := confine.BoundaryOf(c)
			if tc.closed != "" && boundary.Filesystem.Verdict(confine.AccessRead, tc.closed).Allowed {
				t.Fatalf("the boundary reads %s, so this case closes nothing", tc.closed)
			}
			listed := map[confine.SandboxRoot]bool{}
			writable := map[string]bool{}
			for _, root := range roots {
				listed[root] = true
				writable[root.Path] = writable[root.Path] || root.Access == confine.AccessWrite
				if !boundary.Filesystem.Verdict(root.Access, root.Path).Allowed || !boundary.Filesystem.Verdict(confine.AccessRead, root.Path).Allowed {
					t.Errorf("%+v is listed and refused", root)
				}
			}
			for _, path := range boundary.WriteRoots {
				path = fspath.CanonicalPath(path)
				allowed := boundary.Filesystem.Verdict(confine.AccessWrite, path).Allowed && boundary.Filesystem.Verdict(confine.AccessRead, path).Allowed
				if writable[path] != allowed {
					t.Errorf("write root %s: listed %t, allowed %t", path, writable[path], allowed)
				}
			}
			for _, path := range append(tc.req.GrantedWriteRoots, operator) {
				if !listed[confine.SandboxRoot{Path: path, Access: confine.AccessWrite, Source: confine.RootGrant}] {
					t.Errorf("granted %s is missing", path)
				}
			}
			if !listed[confine.SandboxRoot{Path: project, Access: confine.AccessWrite, Source: confine.RootAttached}] {
				t.Error("the project is missing")
			}
		})
	}
}

// Without a boundary there is no answer, rather than an empty one.
func TestSandboxRootsNeedABoundary(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "off")
	if roots, ok := confine.SandboxRoots(confine.Request{Roots: []string{t.TempDir()}}); ok || roots != nil {
		t.Fatalf("listed %+v without a boundary", roots)
	}
}
