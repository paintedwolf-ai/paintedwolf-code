package git

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestLandWorktreeConflictPreservesQuotedPathNames(t *testing.T) {
	t.Parallel()
	mgr, dir := initWorktreeRepo(t)
	base, err := mgr.Branch(t.Context(), dir)
	testutil.FailErr(t, "base branch", err)

	relPath := filepath.Join("dir", `a "quoted" file.txt`)
	baseFile := filepath.Join(dir, relPath)
	testutil.FailErr(t, "mkdir base", os.MkdirAll(filepath.Dir(baseFile), 0o700))
	testutil.FailErr(t, "write seed", os.WriteFile(baseFile, []byte("seed\n"), 0o600))
	_, err = mgr.Commit(t.Context(), dir, GitCommitOpts{Message: "seed", Paths: []string{filepath.ToSlash(relPath)}})
	testutil.FailErr(t, "commit seed", err)

	req := WorktreeLandRequest{
		BaseDir:      dir,
		BaseBranch:   base,
		WorktreePath: filepath.Join(worktreeParent(t), "topic-quoted"),
		Branch:       "session/topic-quoted",
	}
	testutil.FailErr(t, "add worktree", mgr.AddWorktree(t.Context(), dir, req.WorktreePath, req.Branch, base))

	// Conflicting edits on both branches.
	testutil.FailErr(t, "write base", os.WriteFile(baseFile, []byte("base version\n"), 0o600))
	_, err = mgr.Commit(t.Context(), dir, GitCommitOpts{Message: "base edit", Paths: []string{filepath.ToSlash(relPath)}})
	testutil.FailErr(t, "commit base", err)

	topicFile := filepath.Join(req.WorktreePath, relPath)
	testutil.FailErr(t, "write topic", os.WriteFile(topicFile, []byte("topic version\n"), 0o600))
	_, err = mgr.Commit(t.Context(), req.WorktreePath, GitCommitOpts{Message: "topic edit", Paths: []string{filepath.ToSlash(relPath)}})
	testutil.FailErr(t, "commit topic", err)

	_, err = mgr.LandWorktree(t.Context(), req)
	var conflict *MergeConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("land error = %v, want *MergeConflictError", err)
	}
	wantPaths := []string{filepath.ToSlash(relPath)}
	if !reflect.DeepEqual(conflict.Paths, wantPaths) {
		t.Fatalf("conflict paths = %#v, want %#v", conflict.Paths, wantPaths)
	}
	if conflict.PathsUnavailable {
		t.Fatal("conflict.PathsUnavailable = true, want false when diff succeeded")
	}
}

func TestSplitNullTerminatedPathsAndUnavailableConflictMessage(t *testing.T) {
	t.Parallel()
	got := splitNullTerminatedPaths([]byte(" leading space.txt\x00dir/\"quoted\" name.go\x00trailing.txt \x00"))
	want := []string{" leading space.txt", `dir/"quoted" name.go`, "trailing.txt "}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("splitNullTerminatedPaths = %#v, want %#v", got, want)
	}

	err := &MergeConflictError{PathsUnavailable: true}
	if err.Error() == (&MergeConflictError{}).Error() {
		t.Fatalf("PathsUnavailable error %q must be distinct from ordinary empty conflict message", err.Error())
	}
}

func TestAbortFailedMergeSetsPathsUnavailableWhenDiffFails(t *testing.T) {
	t.Parallel()
	mgr, dir := initWorktreeRepo(t)
	base, err := mgr.Branch(t.Context(), dir)
	testutil.FailErr(t, "base branch", err)

	wtPath := filepath.Join(worktreeParent(t), "topic-diff-fail")
	topicBranch := "session/topic-diff-fail"
	testutil.FailErr(t, "add worktree", mgr.AddWorktree(t.Context(), dir, wtPath, topicBranch, base))

	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base edit\n"), 0o600))
	_, err = mgr.Commit(t.Context(), dir, GitCommitOpts{Message: "base edit", Paths: []string{"base.txt"}})
	testutil.FailErr(t, "commit base", err)

	testutil.FailErr(t, "write topic", os.WriteFile(filepath.Join(wtPath, "base.txt"), []byte("topic edit\n"), 0o600))
	_, err = mgr.Commit(t.Context(), wtPath, GitCommitOpts{Message: "topic edit", Paths: []string{"base.txt"}})
	testutil.FailErr(t, "commit topic", err)

	gittest.Run(t, dir, "config", "diff.orderFile", filepath.Join(t.TempDir(), "missing-orderfile"))

	effect, finish, err := gitstate.BeginMutation(t.Context(), dir, nil)
	testutil.FailErr(t, "begin mutation", err)
	defer finish()

	err = mergeCommit(effect, dir, topicBranch, "merge topic")
	var conflict *MergeConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("mergeCommit error = %v, want *MergeConflictError", err)
	}
	if !conflict.PathsUnavailable {
		t.Fatalf("conflict.PathsUnavailable = false, want true")
	}
	if len(conflict.Paths) != 0 {
		t.Fatalf("conflict.Paths = %#v, want empty", conflict.Paths)
	}
	if _, statErr := os.Stat(filepath.Join(dir, ".git", "MERGE_HEAD")); !os.IsNotExist(statErr) {
		t.Fatalf("MERGE_HEAD still present after abort: %v", statErr)
	}
}
