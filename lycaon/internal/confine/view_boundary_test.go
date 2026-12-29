package confine_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestViewStorageIsDeniedAfterEveryGrant(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve", err)
	storage := filepath.Join(base, "storage")
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(storage, "inner"), 0o700))
	boundary := confine.BoundaryOf(&confine.Confinement{
		Roots:             []string{base},
		GrantedWriteRoots: []string{storage},
		ReadRoots:         []string{storage},
		View:              confine.ViewBoundary{DeniedPaths: []string{storage}},
	})
	if !boundary.Applied {
		t.Fatal("boundary not applied")
	}
	inner := filepath.Join(storage, "inner", "file")
	read := boundary.Filesystem.Verdict(confine.AccessRead, inner)
	if read.Allowed || read.Layer != confine.FloorReadControlPlane || !read.Layer.Recovery().Terminal() {
		t.Fatalf("read verdict = %+v", read)
	}
	write := boundary.Filesystem.Verdict(confine.AccessWrite, inner)
	if write.Allowed || write.Layer != confine.FloorControlPlane || !write.Layer.Recovery().Terminal() {
		t.Fatalf("write verdict = %+v", write)
	}
	if outside := boundary.Filesystem.Verdict(confine.AccessWrite, filepath.Join(base, "file")); !outside.Allowed {
		t.Fatalf("the rest of the root was closed: %+v", outside)
	}
}

// A rule written on an alias applies to nothing, so the floor holds the path's canonical form.
func TestViewStorageRuleNamesTheCanonicalPath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve", err)
	storage := filepath.Join(base, "storage")
	testutil.FailErr(t, "mkdir", os.Mkdir(storage, 0o700))
	alias := filepath.Join(base, "alias")
	testutil.FailErr(t, "symlink", os.Symlink(storage, alias))
	verdict := confine.BoundaryOf(&confine.Confinement{Roots: []string{base}, View: confine.ViewBoundary{DeniedPaths: []string{alias}}}).Filesystem.Verdict(confine.AccessWrite, storage)
	if verdict.Allowed {
		t.Fatalf("canonical path allowed through an aliased rule: %+v", verdict)
	}
}

// A view's boundary is a live host fact: it stays out of the reviewed digest.
func TestViewBoundaryRequestReachesTheConfinement(t *testing.T) {
	admissiontest.Enable(t)
	testutil.RequireConfinement(t, confine.Available())
	root := t.TempDir()
	box, ok := confine.DefaultConfinement(confine.Request{
		Roots: []string{root}, Egress: confine.EgressDeny,
		View: confine.ViewBoundary{DeniedPaths: []string{"", root + "/s", root + "/s"}, DeniedLoopbackPorts: []uint16{0, 7, 7}},
	})
	if !ok {
		t.Fatal("no confinement")
	}
	if len(box.View.DeniedPaths) != 1 || len(box.View.DeniedLoopbackPorts) != 1 || box.View.DeniedLoopbackPorts[0] != 7 {
		t.Fatalf("view = %+v", box.View)
	}
}

// A branch's own tree stays open below a base closed to it, and its pristine tree beside it stays
// readable and refuses writes.
func TestReopenedRootAndReadOnlyPristineVerdicts(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve", err)
	own := filepath.Join(base, "own")
	pristine := filepath.Join(base, "own.meta", "pristine")
	testutil.FailErr(t, "mkdir", os.MkdirAll(pristine, 0o700))
	testutil.FailErr(t, "mkdir", os.MkdirAll(own, 0o700))
	boundary := confine.BoundaryOf(&confine.Confinement{
		Roots: []string{own},
		View:  confine.ViewBoundary{DeniedPaths: []string{base}, ReopenedPaths: []string{own}, ReopenedReadPaths: []string{pristine}},
	})
	rules := boundary.Filesystem
	if !rules.Verdict(confine.AccessRead, filepath.Join(own, "f")).Allowed || !rules.Verdict(confine.AccessWrite, filepath.Join(own, "f")).Allowed {
		t.Fatal("the worker's own root was closed")
	}
	for _, access := range []confine.FilesystemAccess{confine.AccessRead, confine.AccessWrite} {
		if rules.Verdict(access, filepath.Join(base, "sibling", "f")).Allowed {
			t.Fatalf("a sibling allowed %s", access)
		}
	}
	if !rules.Verdict(confine.AccessRead, filepath.Join(pristine, "f")).Allowed {
		t.Fatal("the pristine tree must stay readable")
	}
	if v := rules.Verdict(confine.AccessWrite, filepath.Join(pristine, "f")); v.Allowed || !v.Layer.Recovery().Terminal() {
		t.Fatalf("pristine write verdict = %+v", v)
	}
}

// A worker can use its own placed branch, and the placement folder around it stays out of reach.
func TestPlacedBranchVerdictsMatchTheStateFolder(t *testing.T) {
	f := newPlacementGrantFixture(t)
	rules := confine.BoundaryOf(&confine.Confinement{Roots: []string{f.branch}, ReadRoots: []string{f.branch}}).Filesystem
	inside := filepath.Join(f.branch, "f")
	if !rules.Verdict(confine.AccessRead, inside).Allowed || !rules.Verdict(confine.AccessWrite, inside).Allowed {
		t.Fatal("a worker could not use its own placed branch")
	}
	if rules.Verdict(confine.AccessRead, f.marker).Allowed || rules.Verdict(confine.AccessWrite, f.marker).Allowed {
		t.Fatal("the placement folder is reachable")
	}
	if refused, _ := confine.AttachedWriteRootRefused(f.folder); !refused {
		t.Fatal("a write root at the placement folder was admitted")
	}
}
