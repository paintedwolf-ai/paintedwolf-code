package confine_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every listed access is one the kernel boundary for the same request allows,
// every directory opened for writing is listed, and a path whose reads are
// denied is absent however it was offered.
func TestSandboxRootsMatchTheBoundary(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	admissiontest.Enable(t)
	dir := func() string { return fspath.CanonicalPath(t.TempDir()) }
	project, granted, read, hidden, operator := dir(), dir(), dir(), dir(), dir()
	t.Setenv("LYCAON_SANDBOX_WRITE_ROOTS", operator)
	for _, tc := range []struct {
		name string
		req  confine.Request
	}{
		{"plain", confine.Request{Roots: []string{project}}},
		{"granted", confine.Request{Roots: []string{project}, GrantedWriteRoots: []string{granted}, GrantedReadRoots: []string{read}}},
		{"hidden", confine.Request{Roots: []string{project}, GrantedReadRoots: []string{hidden}, ReadDenyPaths: []string{hidden}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roots, ok := confine.SandboxRoots(tc.req)
			c, confined := confine.DefaultConfinement(tc.req)
			if !ok || !confined {
				t.Fatal("no boundary")
			}
			boundary := confine.BoundaryOf(c)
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
