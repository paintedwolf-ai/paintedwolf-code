package privategit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func waitForKeepers(t *testing.T, mgr *Manager, viewID string) {
	t.Helper()
	view, err := getManagedView(mgr, viewID)
	testutil.FailErr(t, "find view", err)
	view.keepers.Wait()
}

func projectWithHistory(t *testing.T, commits int) string {
	t.Helper()
	trunk := t.TempDir()
	for i := range commits {
		testutil.FailErr(t, "file", os.WriteFile(filepath.Join(trunk, "file"), fmt.Appendf(nil, "%d\n", i), 0o644))
		if i == 0 {
			gittest.InitCommit(t, trunk, "first")
			continue
		}
		gittest.Run(t, trunk, "commit", "-qam", fmt.Sprint(i))
	}
	return trunk
}

func storeTraffic(mgr *Manager) int64 {
	metrics := mgr.Store().Metrics()
	return metrics.ObjectsImported + metrics.ObjectsReused
}

// The project's history is listed once per worker, however many checkpoints follow.
func TestACheckpointListsOnlyWhatIsNew(t *testing.T) {
	t.Parallel()
	const history = 60
	trunk := projectWithHistory(t, history)
	mgr := newTestManager(t, t.TempDir())
	newMountedViewWithManager(t, mgr, "w", trunk)
	git := NewGitExecutor(mgr, "w")
	checkpoint := func(name string) *CheckpointGitState {
		t.Helper()
		_, err := git.Run(t.Context(), ".", "commit", "--allow-empty", "-m", name)
		testutil.FailErr(t, "commit", err)
		state, err := mgr.CaptureCheckpointGitState(t.Context(), "w", name)
		testutil.FailErr(t, "checkpoint", err)
		testutil.FailErr(t, "export", mgr.ExportCheckpointObjects(t.Context(), "w", state, filepath.Join(t.TempDir(), "out")))
		testutil.FailErr(t, "the checkpoint's history", mgr.VerifyCheckpointHistory(t.Context(), state))
		return state
	}
	checkpoint("one")
	first := storeTraffic(mgr)
	if first < history {
		t.Fatalf("the first checkpoint read %d objects of %d commits", first, history)
	}
	state := checkpoint("two")
	if again := storeTraffic(mgr) - first; again >= history {
		t.Fatalf("the second checkpoint read %d objects", again)
	}
	if len(state.Artifact.ReachableOIDs) >= history {
		t.Fatalf("the checkpoint's record names %d objects", len(state.Artifact.ReachableOIDs))
	}
}

// What a worker starts from is the store's before the worker adds anything, so the project may drop it.
func TestAProjectMayDropWhatAWorkerStartedFrom(t *testing.T) {
	t.Parallel()
	trunk := projectWithHistory(t, 3)
	backing := t.TempDir()
	mgr := newTestManager(t, backing)
	core := newMountedViewWithManager(t, mgr, "w", trunk)
	_, err := core.Stat(inFolder(".git/HEAD"))
	testutil.FailErr(t, "start", err)
	waitForKeepers(t, mgr, "w")
	started := gittest.Run(t, trunk, "rev-parse", "HEAD")
	gittest.Run(t, trunk, "checkout", "-q", "--orphan", "other")
	gittest.Run(t, trunk, "commit", "-qm", "other")
	gittest.Run(t, trunk, "branch", "-D", "main")
	gittest.Run(t, trunk, "reflog", "expire", "--expire=now", "--all")
	gittest.Run(t, trunk, "gc", "--prune=now")

	git := NewGitExecutor(mgr, "w")
	_, err = git.Run(t.Context(), ".", "commit", "--allow-empty", "-m", "on top")
	testutil.FailErr(t, "commit", err)
	log, err := git.Run(t.Context(), ".", "rev-list", "HEAD")
	testutil.FailErr(t, "read history", err)
	if !strings.Contains(log, started) {
		t.Fatalf("history %q lacks %s", log, started)
	}
	state, err := mgr.CaptureCheckpointGitState(t.Context(), "w", "checkpoint")
	testutil.FailErr(t, "checkpoint", err)
	testutil.FailErr(t, "the checkpoint's history", mgr.VerifyCheckpointHistory(t.Context(), state))
}

// A later process finds the repository ready, even when the earlier one ended before it kept anything.
func TestAnEarlierRepositoryBorrowsFromTheProject(t *testing.T) {
	t.Parallel()
	trunk := projectWithHistory(t, 2)
	gittest.Run(t, trunk, "branch", "topic", gittest.Run(t, trunk, "commit-tree", "-m", "topic", "HEAD^{tree}"))
	backing := t.TempDir()
	mgr := newTestManager(t, backing)
	newMountedViewWithManager(t, mgr, "w", trunk)
	git := NewGitExecutor(mgr, "w")
	_, err := git.Run(t.Context(), ".", "commit", "--allow-empty", "-m", "before")
	testutil.FailErr(t, "commit", err)
	waitForKeepers(t, mgr, "w")

	later := newTestManager(t, backing)
	core := newMountedViewWithManager(t, later, "w", trunk)
	git = NewGitExecutor(later, "w")
	for ref, want := range map[string]string{"HEAD": "before\n", "topic": "topic\n"} {
		got, err := git.Run(t.Context(), ".", "log", "-1", "--format=%s", ref)
		testutil.FailErr(t, "read "+ref, err)
		if got != want {
			t.Errorf("%s: %q", ref, got)
		}
	}
	if _, err := core.Lstat(layeredfs.QualifiedPath{RootID: "primary", Rel: ".git/project-objects/0"}); err != nil {
		t.Errorf("the project's objects: %v", err)
	}
}
