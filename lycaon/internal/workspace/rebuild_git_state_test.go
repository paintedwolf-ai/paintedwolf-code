//go:build darwin || linux

package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestClearedAndRebuiltWorkerFolderKeepsGitTagsStashesAndStagedIndex(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(source, "base.txt"), []byte("base\n"), 0o644))
	testutil.FailErr(t, "write staged", os.WriteFile(filepath.Join(source, "staged.txt"), []byte("orig\n"), 0o644))
	testutil.FailErr(t, "write stashed", os.WriteFile(filepath.Join(source, "stashed.txt"), []byte("clean\n"), 0o644))
	gittest.InitCommit(t, source, "initial")

	state := newPlacementFixture(t, Filesystem{}).state
	mgr := recoveryManagerAt(t, state)
	binding, err := mgr.CreateWorkerWorkspace(ctx, source, "worker-git-keep")
	testutil.FailErr(t, "create worker branch", err)
	root := binding.Root
	t.Cleanup(func() {
		releaseBranchClaimState(root)
		sharedBranchViews.Delete(filepath.Clean(root))
	})

	// 1. Commit and create both lightweight and annotated tags.
	testutil.FailErr(t, "write committed", os.WriteFile(filepath.Join(root, "committed.txt"), []byte("hello\n"), 0o644))
	gittest.Run(t, root, "add", "committed.txt")
	gittest.Run(t, root, "commit", "-m", "worker commit")
	gittest.Run(t, root, "tag", "v1-light")
	gittest.Run(t, root, "tag", "-a", "v2-annot", "-m", "annotated release")

	// 2. Create two stashes so multi-entry stash stack order and messages are tested.
	testutil.FailErr(t, "edit stashed 1", os.WriteFile(filepath.Join(root, "stashed.txt"), []byte("stash-one\n"), 0o644))
	gittest.Run(t, root, "stash", "push", "-m", "first-stash")
	testutil.FailErr(t, "edit stashed 2", os.WriteFile(filepath.Join(root, "stashed.txt"), []byte("stash-two\n"), 0o644))
	gittest.Run(t, root, "stash", "push", "-m", "second-stash")

	// 3. Stage modifications, a new file, and a deletion, plus an unstaged edit on top of a staged file.
	testutil.FailErr(t, "stage mod", os.WriteFile(filepath.Join(root, "staged.txt"), []byte("staged-v1\n"), 0o644))
	gittest.Run(t, root, "add", "staged.txt")
	testutil.FailErr(t, "unstaged mod", os.WriteFile(filepath.Join(root, "staged.txt"), []byte("unstaged-v2\n"), 0o644))
	testutil.FailErr(t, "new staged", os.WriteFile(filepath.Join(root, "new_staged.txt"), []byte("new-staged\n"), 0o644))
	gittest.Run(t, root, "add", "new_staged.txt")
	gittest.Run(t, root, "rm", "base.txt")

	wantLight := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/tags/v1-light"))
	wantAnnot := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/tags/v2-annot"))
	wantStashList := strings.TrimSpace(gittest.Run(t, root, "stash", "list"))
	wantStash0 := gittest.Run(t, root, "show", "stash@{0}:stashed.txt")
	wantStash1 := gittest.Run(t, root, "show", "stash@{1}:stashed.txt")
	wantStagedIndex := gittest.Run(t, root, "ls-files", "--stage")
	wantCachedDiff := gittest.Run(t, root, "diff", "--cached")

	// Publish checkpoint, verify the repository state proves rebuildable from the checkpoint,
	// then clear the worker folder and rebuild from the checkpoint.
	cpID, err := PublishBranchCheckpoint(ctx, state, root)
	testutil.FailErr(t, "publish checkpoint", err)
	if cpID == "" {
		t.Fatal("expected published checkpoint ID")
	}

	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	testutil.FailErr(t, "load meta", err)
	_, manifest, err := meta.OpenPublication(state, cpID)
	testutil.FailErr(t, "open publication", err)
	layout, err := layoutFromJobMeta(meta)
	testutil.FailErr(t, "layout", err)
	_, err = repositoryEvidence(ctx, state, root, layout.Roots, &manifest, true)
	testutil.FailErr(t, "verify repository rebuilds from checkpoint", err)

	preparePreviouslyEvictedCopy(t, mgr, root)
	testutil.FailErr(t, "evict worker branch", mgr.EvictWorkerBranch(ctx, root, nil))
	if _, statErr := os.Lstat(root); !os.IsNotExist(statErr) {
		t.Fatalf("expected worker folder to be evicted, got stat err: %v", statErr)
	}

	releaseBranchClaimState(root)
	sharedBranchViews.Delete(filepath.Clean(root))

	rebuiltMgr := recoveryManagerAt(t, state)
	built, err := rebuiltMgr.RebuildRecoveredBranch(ctx, root)
	testutil.FailErr(t, "rebuild worker branch", err)
	if !built {
		t.Fatal("expected RebuildRecoveredBranch to rebuild from checkpoint")
	}

	gotLight := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/tags/v1-light"))
	if gotLight != wantLight {
		t.Errorf("lightweight tag v1-light = %q, want %q", gotLight, wantLight)
	}
	gotAnnot := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "refs/tags/v2-annot"))
	if gotAnnot != wantAnnot {
		t.Errorf("annotated tag v2-annot = %q, want %q", gotAnnot, wantAnnot)
	}
	gotStashList := strings.TrimSpace(gittest.Run(t, root, "stash", "list"))
	if gotStashList != wantStashList {
		t.Errorf("stash list after rebuild =\n%s\nwant:\n%s", gotStashList, wantStashList)
	}
	if got := gittest.Run(t, root, "show", "stash@{0}:stashed.txt"); got != wantStash0 {
		t.Errorf("stash@{0}:stashed.txt = %q, want %q", got, wantStash0)
	}
	if got := gittest.Run(t, root, "show", "stash@{1}:stashed.txt"); got != wantStash1 {
		t.Errorf("stash@{1}:stashed.txt = %q, want %q", got, wantStash1)
	}
	gotStagedIndex := gittest.Run(t, root, "ls-files", "--stage")
	if gotStagedIndex != wantStagedIndex {
		t.Errorf("staged index after rebuild =\n%s\nwant:\n%s", gotStagedIndex, wantStagedIndex)
	}
	gotCachedDiff := gittest.Run(t, root, "diff", "--cached")
	if gotCachedDiff != wantCachedDiff {
		t.Errorf("git diff --cached after rebuild =\n%s\nwant:\n%s", gotCachedDiff, wantCachedDiff)
	}
	gotWorktree, err := os.ReadFile(filepath.Join(root, "staged.txt"))
	testutil.FailErr(t, "read worktree staged.txt", err)
	if string(gotWorktree) != "unstaged-v2\n" {
		t.Errorf("worktree staged.txt = %q, want %q", string(gotWorktree), "unstaged-v2\n")
	}
}
