//go:build darwin || linux

package workspace

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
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

func TestCheckpointManifestHoldsOnlyStagedIndexDiffs(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	gittest.Run(t, source, "init")
	gittest.Run(t, source, "config", "user.name", "Test")
	gittest.Run(t, source, "config", "user.email", "test@example.com")

	const fileCount = 2000
	var fastImport bytes.Buffer
	fastImport.WriteString("commit refs/heads/main\n")
	fastImport.WriteString("committer Test <test@example.com> 1700000000 +0000\n")
	fastImport.WriteString("data 4\ninit\n")
	for i := range fileCount {
		fmt.Fprintf(&fastImport, "M 100644 inline dir%02d/file%04d.txt\ndata 6\nhello\n\n", i/100, i)
	}
	cmd := exec.Command("git", "fast-import", "--quiet")
	cmd.Dir = source
	cmd.Stdin = &fastImport
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git fast-import: %v: %s", err, out)
	}
	gittest.Run(t, source, "checkout", "-f", "main")

	state := newPlacementFixture(t, Filesystem{}).state
	mgr := recoveryManagerAt(t, state)
	binding, err := mgr.CreateWorkerWorkspace(ctx, source, "worker-large-index")
	testutil.FailErr(t, "create worker branch", err)
	root := binding.Root
	t.Cleanup(func() {
		releaseBranchClaimState(root)
		sharedBranchViews.Delete(filepath.Clean(root))
	})

	// 1. Nothing staged: only an unstaged file change.
	testutil.FailErr(t, "write unstaged", os.WriteFile(filepath.Join(root, "unstaged.txt"), []byte("work\n"), 0o644))
	cpNothing, err := PublishBranchCheckpoint(ctx, state, root)
	testutil.FailErr(t, "publish checkpoint with nothing staged", err)
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	testutil.FailErr(t, "load meta", err)
	_, manifestNothing, err := meta.OpenPublication(state, cpNothing)
	testutil.FailErr(t, "open publication (nothing staged)", err)
	rawNothing, err := json.Marshal(manifestNothing)
	testutil.FailErr(t, "marshal manifest (nothing staged)", err)
	t.Logf("large repo (%d files) manifest size with nothing staged: %d bytes (staged_index entries: %d)",
		fileCount, len(rawNothing), len(manifestNothing.PrivateGit.StagedIndex))
	if len(manifestNothing.PrivateGit.StagedIndex) != 0 {
		t.Fatalf("staged_index with nothing staged = %d entries, want 0", len(manifestNothing.PrivateGit.StagedIndex))
	}
	if len(rawNothing) > 32*1024 {
		t.Fatalf("manifest with nothing staged is %d bytes, expected < 32 KiB", len(rawNothing))
	}

	// 2. One file staged.
	testutil.FailErr(t, "write staged_one", os.WriteFile(filepath.Join(root, "staged_one.txt"), []byte("one\n"), 0o644))
	gittest.Run(t, root, "add", "staged_one.txt")
	cpOne, err := PublishBranchCheckpoint(ctx, state, root)
	testutil.FailErr(t, "publish checkpoint with one file staged", err)
	_, manifestOne, err := meta.OpenPublication(state, cpOne)
	testutil.FailErr(t, "open publication (one staged)", err)
	rawOne, err := json.Marshal(manifestOne)
	testutil.FailErr(t, "marshal manifest (one staged)", err)
	t.Logf("large repo (%d files) manifest size with 1 file staged: %d bytes (staged_index entries: %d)",
		fileCount, len(rawOne), len(manifestOne.PrivateGit.StagedIndex))
	if len(manifestOne.PrivateGit.StagedIndex) != 1 {
		t.Fatalf("staged_index with 1 file staged = %d entries, want 1", len(manifestOne.PrivateGit.StagedIndex))
	}
	if len(rawOne) > 32*1024 {
		t.Fatalf("manifest with 1 file staged is %d bytes, expected < 32 KiB", len(rawOne))
	}

	// 3. Conflict stages (1, 2, 3) on a tracked file round-trip across clear-and-rebuild.
	oidBase := strings.TrimSpace(gittest.Run(t, root, "hash-object", "-w", "--stdin"))
	// Use existing blobs from HEAD and staged_one.txt for conflict stages.
	oidOurs := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD:dir00/file0000.txt"))
	oidTheirs := strings.TrimSpace(gittest.Run(t, root, "rev-parse", ":staged_one.txt"))
	conflictInput := fmt.Sprintf("0 0000000000000000000000000000000000000000\tdir00/file0000.txt\x00100644 %s 1\tdir00/file0000.txt\x00100644 %s 2\tdir00/file0000.txt\x00100644 %s 3\tdir00/file0000.txt\x00",
		oidBase, oidOurs, oidTheirs)
	uCmd := exec.Command("git", "update-index", "-z", "--index-info")
	uCmd.Dir = root
	uCmd.Stdin = strings.NewReader(conflictInput)
	if out, err := uCmd.CombinedOutput(); err != nil {
		t.Fatalf("seed conflict stages: %v: %s", err, out)
	}
	wantStage := gittest.Run(t, root, "ls-files", "--stage", "dir00/file0000.txt", "staged_one.txt")

	cpConflict, err := PublishBranchCheckpoint(ctx, state, root)
	testutil.FailErr(t, "publish conflict checkpoint", err)
	_, manifestConflict, err := meta.OpenPublication(state, cpConflict)
	testutil.FailErr(t, "open conflict publication", err)
	layout, err := layoutFromJobMeta(meta)
	testutil.FailErr(t, "layout", err)
	_, err = repositoryEvidence(ctx, state, root, layout.Roots, &manifestConflict, true)
	testutil.FailErr(t, "verify conflict repository rebuilds from checkpoint", err)

	preparePreviouslyEvictedCopy(t, mgr, root)
	testutil.FailErr(t, "evict worker branch", mgr.EvictWorkerBranch(ctx, root, nil))
	releaseBranchClaimState(root)
	sharedBranchViews.Delete(filepath.Clean(root))

	rebuiltMgr := recoveryManagerAt(t, state)
	built, err := rebuiltMgr.RebuildRecoveredBranch(ctx, root)
	testutil.FailErr(t, "rebuild conflict worker branch", err)
	if !built {
		t.Fatal("expected RebuildRecoveredBranch to rebuild")
	}
	gotStage := gittest.Run(t, root, "ls-files", "--stage", "dir00/file0000.txt", "staged_one.txt")
	if gotStage != wantStage {
		t.Errorf("conflict stages after rebuild =\n%s\nwant:\n%s", gotStage, wantStage)
	}
}

func TestExoticIndexStatesAreNotSilentlyLost(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, root string)
	}{
		{
			name: "intent_to_add",
			setup: func(t *testing.T, root string) {
				testutil.FailErr(t, "write ita", os.WriteFile(filepath.Join(root, "ita.txt"), []byte("later\n"), 0o644))
				gittest.Run(t, root, "add", "-N", "ita.txt")
			},
		},
		{
			name: "skip_worktree",
			setup: func(t *testing.T, root string) {
				gittest.Run(t, root, "update-index", "--skip-worktree", "keep/a.txt")
			},
		},
		{
			name: "assume_unchanged",
			setup: func(t *testing.T, root string) {
				gittest.Run(t, root, "update-index", "--assume-unchanged", "keep/a.txt")
			},
		},
		{
			name: "sparse_index",
			setup: func(t *testing.T, root string) {
				gittest.Run(t, root, "sparse-checkout", "init", "--cone", "--sparse-index")
				gittest.Run(t, root, "sparse-checkout", "set", "keep")
			},
		},
		{
			name: "non_utf8_path",
			setup: func(t *testing.T, root string) {
				oid := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD:keep/a.txt"))
				raw := append([]byte("100644 "+oid+" 0\tbad-"), 0xff)
				raw = append(raw, []byte("-name.txt\x00")...)
				cmd := exec.Command("git", "update-index", "-z", "--index-info")
				cmd.Dir = root
				cmd.Stdin = bytes.NewReader(raw)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("seed non-utf8 index entry: %v: %s", err, out)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			source := t.TempDir()
			testutil.FailErr(t, "mkdir keep", os.MkdirAll(filepath.Join(source, "keep"), 0o755))
			testutil.FailErr(t, "mkdir drop", os.MkdirAll(filepath.Join(source, "drop"), 0o755))
			testutil.FailErr(t, "write keep/a", os.WriteFile(filepath.Join(source, "keep", "a.txt"), []byte("a\n"), 0o644))
			testutil.FailErr(t, "write drop/b", os.WriteFile(filepath.Join(source, "drop", "b.txt"), []byte("b\n"), 0o644))
			gittest.InitCommit(t, source, "initial")

			state := newPlacementFixture(t, Filesystem{}).state
			mgr := recoveryManagerAt(t, state)
			binding, err := mgr.CreateWorkerWorkspace(ctx, source, "worker-exotic-"+tc.name)
			testutil.FailErr(t, "create worker branch", err)
			root := binding.Root
			t.Cleanup(func() {
				releaseBranchClaimState(root)
				sharedBranchViews.Delete(filepath.Clean(root))
			})

			tc.setup(t, root)

			cpID, err := PublishBranchCheckpoint(ctx, state, root)
			testutil.FailErr(t, "publish checkpoint", err)
			meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
			testutil.FailErr(t, "load meta", err)
			_, manifest, err := meta.OpenPublication(state, cpID)
			testutil.FailErr(t, "open publication", err)

			for _, entry := range manifest.PrivateGit.StagedIndex {
				if strings.ContainsRune(entry.Path, '\ufffd') {
					t.Fatalf("manifest staged_index contains replacement character in mangled path %q", entry.Path)
				}
			}

			layout, err := layoutFromJobMeta(meta)
			testutil.FailErr(t, "layout", err)
			if _, err := repositoryEvidence(ctx, state, root, layout.Roots, &manifest, true); err == nil {
				t.Fatalf("case %s: repositoryEvidence allowed eviction even though exotic index state cannot be rebuilt", tc.name)
			}
		})
	}
}

func TestClearedAndRebuiltWorkerFolderKeepsMadeRepositoryStashesAndStagedIndex(t *testing.T) {
	ctx := t.Context()
	source := t.TempDir()
	testutil.FailErr(t, "write root file", os.WriteFile(filepath.Join(source, "root.txt"), []byte("root\n"), 0o644))
	gittest.InitCommit(t, source, "initial")

	state := newPlacementFixture(t, Filesystem{}).state
	mgr := recoveryManagerAt(t, state)
	binding, err := mgr.CreateWorkerWorkspace(ctx, source, "worker-made-repo-keep")
	testutil.FailErr(t, "create worker branch", err)
	root := binding.Root
	t.Cleanup(func() {
		releaseBranchClaimState(root)
		sharedBranchViews.Delete(filepath.Clean(root))
	})

	madeDir := filepath.Join(root, "made_repo")
	testutil.FailErr(t, "mkdir made_repo", os.MkdirAll(madeDir, 0o755))
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(madeDir, "base.txt"), []byte("base\n"), 0o644))
	testutil.FailErr(t, "write staged", os.WriteFile(filepath.Join(madeDir, "staged.txt"), []byte("orig\n"), 0o644))
	testutil.FailErr(t, "write stashed", os.WriteFile(filepath.Join(madeDir, "stashed.txt"), []byte("clean\n"), 0o644))
	gittest.InitCommit(t, madeDir, "made initial")

	// Two stashes so older stash entries (beyond refs/stash tip) are verified.
	testutil.FailErr(t, "edit stashed 1", os.WriteFile(filepath.Join(madeDir, "stashed.txt"), []byte("made-stash-one\n"), 0o644))
	gittest.Run(t, madeDir, "stash", "push", "-m", "made-first-stash")
	testutil.FailErr(t, "edit stashed 2", os.WriteFile(filepath.Join(madeDir, "stashed.txt"), []byte("made-stash-two\n"), 0o644))
	gittest.Run(t, madeDir, "stash", "push", "-m", "made-second-stash")

	// Staged modification, addition, and deletion, plus unstaged edit on top.
	testutil.FailErr(t, "stage mod", os.WriteFile(filepath.Join(madeDir, "staged.txt"), []byte("made-staged-v1\n"), 0o644))
	gittest.Run(t, madeDir, "add", "staged.txt")
	testutil.FailErr(t, "unstaged mod", os.WriteFile(filepath.Join(madeDir, "staged.txt"), []byte("made-unstaged-v2\n"), 0o644))
	testutil.FailErr(t, "new staged", os.WriteFile(filepath.Join(madeDir, "new_staged.txt"), []byte("made-new-staged\n"), 0o644))
	gittest.Run(t, madeDir, "add", "new_staged.txt")
	gittest.Run(t, madeDir, "rm", "base.txt")

	wantStashList := strings.TrimSpace(gittest.Run(t, madeDir, "stash", "list"))
	wantStash0 := gittest.Run(t, madeDir, "show", "stash@{0}:stashed.txt")
	wantStash1 := gittest.Run(t, madeDir, "show", "stash@{1}:stashed.txt")
	wantStagedIndex := gittest.Run(t, madeDir, "ls-files", "--stage")
	wantCachedDiff := gittest.Run(t, madeDir, "diff", "--cached")

	cpID, err := PublishBranchCheckpoint(ctx, state, root)
	testutil.FailErr(t, "publish checkpoint", err)
	if cpID == "" {
		t.Fatal("expected published checkpoint ID")
	}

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

	gotStashList := strings.TrimSpace(gittest.Run(t, madeDir, "stash", "list"))
	if gotStashList != wantStashList {
		t.Errorf("made repo stash list after rebuild =\n%s\nwant:\n%s", gotStashList, wantStashList)
	}
	if got := gittest.Run(t, madeDir, "show", "stash@{0}:stashed.txt"); got != wantStash0 {
		t.Errorf("made repo stash@{0}:stashed.txt = %q, want %q", got, wantStash0)
	}
	if got := gittest.Run(t, madeDir, "show", "stash@{1}:stashed.txt"); got != wantStash1 {
		t.Errorf("made repo stash@{1}:stashed.txt = %q, want %q", got, wantStash1)
	}
	gotStagedIndex := gittest.Run(t, madeDir, "ls-files", "--stage")
	if gotStagedIndex != wantStagedIndex {
		t.Errorf("made repo staged index after rebuild =\n%s\nwant:\n%s", gotStagedIndex, wantStagedIndex)
	}
	gotCachedDiff := gittest.Run(t, madeDir, "diff", "--cached")
	if gotCachedDiff != wantCachedDiff {
		t.Errorf("made repo git diff --cached after rebuild =\n%s\nwant:\n%s", gotCachedDiff, wantCachedDiff)
	}
}
