package privategit

import (
	"errors"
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

// showProject puts the project's objects where a view that only passes for a mounted one names them.
func showProject(t *testing.T, view *managedView) {
	t.Helper()
	view.kernelMounted = true
	shown := filepath.Join(view.worktreeDir, ".git", projectObjectsName)
	testutil.FailErr(t, "make the folder of the project's objects", os.MkdirAll(shown, 0o755))
	objects := filepath.Join(view.trunkDir, ".git", "objects")
	testutil.FailErr(t, "show the project's objects", os.Symlink(objects, filepath.Join(shown, "0")))
}

func privateGitDirOf(t *testing.T, mgr *Manager, viewID string) string {
	t.Helper()
	view, err := getManagedView(mgr, viewID)
	testutil.FailErr(t, "find view", err)
	view.mu.Lock()
	defer view.mu.Unlock()
	return view.repos["."].privateGitDir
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
	started := strings.TrimSpace(gittest.Run(t, trunk, "rev-parse", "HEAD"))
	branch := strings.TrimSpace(gittest.Run(t, trunk, "symbolic-ref", "--short", "HEAD"))
	gittest.Run(t, trunk, "checkout", "-q", "--orphan", "other")
	gittest.Run(t, trunk, "commit", "-qm", "other")
	gittest.Run(t, trunk, "branch", "-D", branch)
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
	gittest.Run(t, trunk, "branch", "topic", strings.TrimSpace(gittest.Run(t, trunk, "commit-tree", "-m", "topic", "HEAD^{tree}")))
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

// No checkpoint could hold what a worker commits on history that is not there, so its Git says so first.
func TestAProjectWithoutItsWholeHistoryIsRefused(t *testing.T) {
	t.Parallel()
	source := projectWithHistory(t, 3)
	gittest.Run(t, source, "config", "uploadpack.allowFilter", "true")
	for name, flag := range map[string]string{"shallow": "--depth=1", "partial": "--filter=blob:none"} {
		clone := filepath.Join(t.TempDir(), "clone")
		gittest.Run(t, source, "-c", "protocol.file.allow=always", "clone", "-q", flag, "file://"+source, clone)
		mgr := newTestManager(t, t.TempDir())
		newMountedViewWithManager(t, mgr, "w", clone)
		if _, err := mgr.InitRepo(t.Context(), "w", "."); !errors.Is(err, ErrCorruptObjectStore) {
			t.Errorf("a %s clone: %v", name, err)
		}
	}
}

// A partial clone with a promisor pack is accepted when every reachable object is present locally,
// and still refused when another branch is missing objects.
func TestACompletePartialCloneIsAccepted(t *testing.T) {
	t.Parallel()
	requirePromisor := func(t *testing.T, repoDir string) {
		t.Helper()
		matches, err := filepath.Glob(filepath.Join(repoDir, ".git", "objects", "pack", "*.promisor"))
		testutil.FailErr(t, "glob promisor", err)
		if len(matches) == 0 {
			t.Fatalf("expected *.promisor in %s", repoDir)
		}
	}

	t.Run("one_commit_partial_clone", func(t *testing.T) {
		t.Parallel()
		source := projectWithHistory(t, 1)
		gittest.Run(t, source, "config", "uploadpack.allowFilter", "true")
		clone := filepath.Join(t.TempDir(), "clone")
		gittest.Run(t, source, "-c", "protocol.file.allow=always", "clone", "-q", "--filter=blob:none", "file://"+source, clone)
		requirePromisor(t, clone)

		mgr := newTestManager(t, t.TempDir())
		newMountedViewWithManager(t, mgr, "w", clone)
		_, err := mgr.InitRepo(t.Context(), "w", ".")
		testutil.FailErr(t, "init complete partial clone", err)
		git := NewGitExecutor(mgr, "w")
		gotHead, err := git.Run(t.Context(), ".", "rev-parse", "HEAD")
		testutil.FailErr(t, "rev-parse HEAD", err)
		wantHead := gittest.Run(t, clone, "rev-parse", "HEAD")
		if strings.TrimSpace(gotHead) != strings.TrimSpace(wantHead) {
			t.Fatalf("HEAD = %q, want %q", strings.TrimSpace(gotHead), strings.TrimSpace(wantHead))
		}
		if _, err := git.Run(t.Context(), ".", "status", "--porcelain"); err != nil {
			t.Fatalf("git status: %v", err)
		}
		state, err := mgr.CaptureCheckpointGitState(t.Context(), "w", "checkpoint")
		testutil.FailErr(t, "checkpoint", err)
		testutil.FailErr(t, "verify checkpoint", mgr.VerifyCheckpointHistory(t.Context(), state))
	})

	t.Run("fetched_complete_partial_clone", func(t *testing.T) {
		t.Parallel()
		source := projectWithHistory(t, 3)
		gittest.Run(t, source, "config", "uploadpack.allowFilter", "true")
		clone := filepath.Join(t.TempDir(), "clone")
		gittest.Run(t, source, "-c", "protocol.file.allow=always", "clone", "-q", "--filter=blob:none", "file://"+source, clone)
		requirePromisor(t, clone)
		// Walking all objects in the partial clone lazily fetches every missing blob from source.
		gittest.Run(t, clone, "-c", "protocol.file.allow=always", "rev-list", "--objects", "--all")
		requirePromisor(t, clone)

		mgr := newTestManager(t, t.TempDir())
		newMountedViewWithManager(t, mgr, "w", clone)
		_, err := mgr.InitRepo(t.Context(), "w", ".")
		testutil.FailErr(t, "init fetched partial clone", err)
		git := NewGitExecutor(mgr, "w")
		gotHead, err := git.Run(t.Context(), ".", "rev-parse", "HEAD")
		testutil.FailErr(t, "rev-parse HEAD", err)
		wantHead := gittest.Run(t, clone, "rev-parse", "HEAD")
		if strings.TrimSpace(gotHead) != strings.TrimSpace(wantHead) {
			t.Fatalf("HEAD = %q, want %q", strings.TrimSpace(gotHead), strings.TrimSpace(wantHead))
		}
		if _, err := git.Run(t.Context(), ".", "status", "--porcelain"); err != nil {
			t.Fatalf("git status: %v", err)
		}
	})

	t.Run("missing_object_on_other_branch_still_refused", func(t *testing.T) {
		t.Parallel()
		source := projectWithHistory(t, 1)
		gittest.Run(t, source, "checkout", "-qb", "other")
		testutil.FailErr(t, "write other", os.WriteFile(filepath.Join(source, "other.txt"), []byte("only on other\n"), 0o644))
		gittest.Run(t, source, "add", "other.txt")
		gittest.Run(t, source, "commit", "-qm", "other")
		gittest.Run(t, source, "checkout", "-q", "-")
		gittest.Run(t, source, "config", "uploadpack.allowFilter", "true")

		clone := filepath.Join(t.TempDir(), "clone")
		gittest.Run(t, source, "-c", "protocol.file.allow=always", "clone", "-q", "--filter=blob:none", "file://"+source, clone)
		requirePromisor(t, clone)

		mgr := newTestManager(t, t.TempDir())
		newMountedViewWithManager(t, mgr, "w", clone)
		if _, err := mgr.InitRepo(t.Context(), "w", "."); !errors.Is(err, ErrCorruptObjectStore) {
			t.Fatalf("partial clone with missing object on other branch: got %v, want %v", err, ErrCorruptObjectStore)
		}
	})
}

// An entry that only announces a file names an object that Git does not write.
func TestAnAnnouncedFileIsKept(t *testing.T) {
	t.Parallel()
	trunk := projectWithHistory(t, 1)
	testutil.FailErr(t, "file", os.WriteFile(filepath.Join(trunk, "announced"), []byte("later\n"), 0o644))
	gittest.Run(t, trunk, "add", "-N", "announced")
	mgr := newTestManager(t, t.TempDir())
	newMountedViewWithManager(t, mgr, "w", trunk)
	state, err := mgr.CaptureCheckpointGitState(t.Context(), "w", "checkpoint")
	testutil.FailErr(t, "checkpoint", err)
	testutil.FailErr(t, "the checkpoint's history", mgr.VerifyCheckpointHistory(t.Context(), state))
}

// Packed, moved, tagged and symbolic refs are the worker's as they are the project's, in one file.
func TestAWorkerHasTheProjectsRefsInOneFile(t *testing.T) {
	t.Parallel()
	trunk := projectWithHistory(t, 3)
	gittest.Run(t, trunk, "branch", "moved", "HEAD~1")
	gittest.Run(t, trunk, "tag", "-a", "-m", "note", "noted")
	gittest.Run(t, trunk, "update-ref", "refs/remotes/origin/topic", "HEAD~2")
	gittest.Run(t, trunk, "pack-refs", "--all")
	gittest.Run(t, trunk, "update-ref", "refs/heads/moved", "HEAD")
	gittest.Run(t, trunk, "tag", "-a", "-m", "note", "later", "HEAD~1")
	gittest.Run(t, trunk, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/topic")

	mgr := newTestManager(t, t.TempDir())
	newMountedViewWithManager(t, mgr, "w", trunk)
	_, err := mgr.InitRepo(t.Context(), "w", ".")
	testutil.FailErr(t, "start", err)
	gitDir := privateGitDirOf(t, mgr, "w")
	const format = "--format=%(refname) %(symref) %(objectname) %(*objectname)"
	want := gittest.Run(t, trunk, "for-each-ref", format)
	if got := gittest.Run(t, filepath.Dir(gitDir), "for-each-ref", format); got != want {
		t.Errorf("the worker's refs:\n%s\nthe project's:\n%s", got, want)
	}
	if files, err := os.ReadDir(filepath.Join(gitDir, "refs", "heads")); err != nil || len(files) > 0 {
		t.Errorf("branches are files of their own: %v %v", files, err)
	}
}
