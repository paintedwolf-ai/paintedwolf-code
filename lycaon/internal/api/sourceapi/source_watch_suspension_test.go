package sourceapi

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSuspendedAndDeletedProjectsCannotRebindCopiedWatch(t *testing.T) {
	repochangetest.Acquire(t)
	server := newSourceHandlerFixture(t, func(d *Deps) { d.WatchNeedsSeed = func(string) bool { return false } })
	p, err := projecttest.CreateWithRoot(t.Context(), server.Watch.ProjectRegistry, fixtureTempDir(t, server))
	testutil.FailErr(t, "create watched project", err)
	trackFixtureRoot(server, p.Roots[0].Path)
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(t.Context(), p.ID) })
	if !server.Watch.ensureWorkspaceWatch(t.Context(), p) {
		t.Fatal("initial binding failed")
	}
	// Project removal fences catalog bindings before suspending, so the
	// binding's own structure warm cannot reopen the root's watcher.
	suspend := func(step string) (release func(), resume func()) {
		release, err := sourcecatalog.Process().Trees.FenceBindings(t.Context(), p.ID, []string{p.Roots[0].Path})
		testutil.FailErr(t, "fence catalog bindings before "+step, err)
		resume, err = server.Watch.SuspendProjectWatch(t.Context(), p.ID)
		testutil.FailErr(t, step, err)
		return release, resume
	}
	release, resume := suspend("suspend project binding")
	if server.Watch.ensureWorkspaceWatch(t.Context(), p) || repochange.Coverage(p.Roots[0].Path).Watching {
		t.Fatal("suspended project rebound")
	}
	beforeGap := repochange.CurrentEpoch(p.Roots[0].Path)
	testutil.FailErr(t, "edit while watch is suspended", os.WriteFile(filepath.Join(p.Roots[0].Path, "missed.txt"), []byte("changed during removal"), 0600))
	release()
	resume()
	resume()
	if !server.Watch.ensureWorkspaceWatch(t.Context(), p) {
		t.Fatal("resumed project did not bind")
	}
	if repochange.EpochCurrent(p.Roots[0].Path, beforeGap) {
		t.Fatal("rebound watch trusted inventory from before the observation gap")
	}
	release, resume = suspend("suspend before deletion")
	defer release()
	testutil.FailErr(t, "delete project", server.Watch.ProjectRegistry.Delete(t.Context(), p.ID))
	resume()
	if server.Watch.ensureWorkspaceWatch(t.Context(), p) {
		t.Fatal("deleted project rebound from copied state")
	}
}
