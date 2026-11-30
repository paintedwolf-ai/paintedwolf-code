package tools

import (
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
)

// A read-only view is read back, never written: processes write only the
// session's scratch, and the view's sources stay denied as for any branch.
func TestReadOnlyConfinesProcessesToScratch(t *testing.T) {
	admissiontest.Enable(t)
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	scratch := filepath.Join(state, "scratch", "worker")
	tctx := ToolContext{
		Identity: InvocationIdentity{WorkerJobID: "review-job"},
		Host:     InvocationHost{SessionScratchDir: scratch},
		Source: InvocationSource{
			WorkerBranchRoot:  "/views/review",
			ReadOnly:          true,
			WorkerSourceRoots: []string{"/src/project"},
			Roots:             []projectroot.RootRef{{ID: "root", Path: "/src/project", IsPrimary: true}},
		},
	}
	if got := ConfineRootsForAction(tctx); len(got) != 0 {
		t.Fatalf("write jail = %v", got)
	}
	if got := ConfineReadRootsForAction(tctx); !slices.Contains(got, "/views/review") {
		t.Fatalf("read allow-backs = %v", got)
	}
	in := ActionConfineInputsForContext(tctx, nil)
	if in.SessionScratchRoot != tctx.Host.SessionScratchDir || !in.ReadOnlyProject || !slices.Contains(in.ReadDenyPaths, "/src/project") || slices.Contains(in.Roots, "/views/review") {
		t.Fatalf("confine inputs = %+v", in)
	}
	if confine.Available() {
		applied := hitl.ContainedForRequest(hitl.ActionConfineRequest(in))
		if !applied.FSJailed || !slices.Contains(applied.WriteRoots, fspath.CanonicalPath(scratch)) {
			t.Fatalf("scratch boundary = %+v", applied)
		}
		for _, path := range []string{"/views/review", "/src/project", filepath.Join(state, "scratch", "sibling"), enginepaths.SessionOutputUnder(state, "worker")} {
			if confine.PathWithinRoots(path, applied.WriteRoots) {
				t.Fatalf("%s accepted as writable", path)
			}
		}
	}
}
