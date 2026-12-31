package sweeps

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/security"
	"github.com/lycaon/lycaon/test/wiring"
)

// TestConformanceWorkspaceReadRetriesADegradedWatch proves what reading the
// workspace may start: a degraded watch is retried, and the only effect is the
// announcement that coverage changed. A healthy watch leaves nothing to do.
func TestConformanceWorkspaceReadRetriesADegradedWatch(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithChangeDebounce(conformanceDebounce))
	hub := h.MemoryHub()
	if hub == nil {
		t.Fatal("the effects observer needs the in-memory event hub")
	}
	var degraded atomic.Bool
	h.Server.Sources.Watch.CoverageForRoot = func(root string) repochange.WatchCoverage {
		coverage := repochange.Coverage(root)
		if degraded.Load() {
			coverage.Complete, coverage.WatchLimit, coverage.Truncated = false, true, 1
		}
		return coverage
	}
	projectDir := h.ProjectDir(t, "degraded")
	testutil.FailErr(t, "write fixture file", os.WriteFile(filepath.Join(projectDir, "README.md"), []byte("degraded\n"), 0o644))
	project := security.CreateTestProjectHTTP(t, h.Server, projectDir)
	if len(project.Roots) > 0 && project.Roots[0].Path != "" {
		projectDir = project.Roots[0].Path
	}
	t.Cleanup(h.ProjectLiveness.ClaimWorkspace(project.ID))
	settleSourceWatcher(t, h.Server.WaitForBackground, hub, projectDir)
	effects := openConformanceEffects(t, h, hub, projectDir, conformanceDebounce)
	ctx := t.Context()

	for _, step := range []struct {
		name     string
		degraded bool
		want     []string
	}{
		{"healthy", false, nil},
		{"degraded", true, []string{"event " + workspaceResync, "store commit"}},
		{"still degraded", true, nil},
	} {
		mark, err := effects.mark(ctx)
		testutil.FailErr(t, step.name+": mark host state", err)
		before, err := effects.tables(ctx)
		testutil.FailErr(t, step.name+": digest host state", err)
		degraded.Store(step.degraded)
		rec := httptest.NewRecorder()
		h.Server.ServeHTTP(rec, security.AuthedRequest(t, http.MethodGet, "/v1/projects/"+project.ID+"/source/workspace", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: read status = %d (body=%s)", step.name, rec.Code, rec.Body.String())
		}
		changes, err := effects.since(ctx, mark)
		testutil.FailErr(t, step.name+": observe host state", err)
		if !slices.Equal(changes, step.want) {
			t.Fatalf("%s: the read changed %v, want %v", step.name, changes, step.want)
		}
		after, err := effects.tables(ctx)
		testutil.FailErr(t, step.name+": digest host state", err)
		if left := hostReadEffects["source_watch_recovery"].permit(changes, before, after); len(left) > 0 {
			t.Fatalf("%s: changes beyond the declared recovery: %v", step.name, left)
		}
	}
}
