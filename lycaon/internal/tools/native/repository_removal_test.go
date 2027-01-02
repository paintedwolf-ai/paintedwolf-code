package native

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// A move replacing a repository folder is quiet when the host keeps the
// replaced folder whole for undo, and asks with Repositories > 0 when it cannot.
func TestMoveOntoAnExistingRepositoryFollowsRecoverability(t *testing.T) {
	t.Run("recoverable stays quiet and restores", func(t *testing.T) {
		tctx, service, p, dir := recoverableToolFixture(t)
		var reviewed []tools.FileChange
		tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewed = append(reviewed, changes...)
			return nil
		}
		clone := filepath.Join(dir, "clone")
		testutil.FailErr(t, "seed clone dir", os.MkdirAll(clone, 0o755))
		testutil.FailErr(t, "seed clone file", os.WriteFile(filepath.Join(clone, "old.txt"), []byte("old\n"), 0o644))
		gittest.InitCommit(t, clone, "seed")
		next := filepath.Join(dir, "next")
		testutil.FailErr(t, "seed next dir", os.MkdirAll(next, 0o755))
		testutil.FailErr(t, "seed next file", os.WriteFile(filepath.Join(next, "new.txt"), []byte("new\n"), 0o644))

		_, err := (&MoveTool{Boundary: nativefixture.Boundary(t)}).Move(t.Context(),
			MoveInput{Pairs: []FilePair{{From: "next", To: "clone"}}, Directories: true}, tctx)
		testutil.FailErr(t, "move dir onto existing repository", err)
		if _, err := os.Lstat(filepath.Join(clone, ".git")); !os.IsNotExist(err) {
			t.Fatalf("replaced repository .git still present: %v", err)
		}
		assertFileBytes(t, filepath.Join(clone, "new.txt"), []byte("new\n"))
		for _, ch := range reviewed {
			if ch.Repositories > 0 {
				t.Errorf("recoverable move asked about %d repositories", ch.Repositories)
			}
		}
		testutil.FailErr(t, "clear moved dir for undo", os.RemoveAll(clone))
		undoLatest(t, service, p, "delete")
		assertFileBytes(t, filepath.Join(clone, "old.txt"), []byte("old\n"))
		if _, err := os.Lstat(filepath.Join(clone, ".git", "HEAD")); err != nil {
			t.Fatalf("restored repository missing .git/HEAD: %v", err)
		}
	})

	t.Run("unrecoverable asks about the replaced repository", func(t *testing.T) {
		tctx, _, _, dir := recoverableToolFixture(t)
		tctx.Source.SourceMutations = nil
		var repoAsks int
		tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			for _, ch := range changes {
				if ch.Repositories > 0 {
					repoAsks++
				}
			}
			return nil
		}
		clone := filepath.Join(dir, "clone")
		testutil.FailErr(t, "seed clone dir", os.MkdirAll(clone, 0o755))
		testutil.FailErr(t, "seed clone file", os.WriteFile(filepath.Join(clone, "old.txt"), []byte("old\n"), 0o644))
		gittest.InitCommit(t, clone, "seed")
		next := filepath.Join(dir, "next")
		testutil.FailErr(t, "seed next dir", os.MkdirAll(next, 0o755))
		testutil.FailErr(t, "seed next file", os.WriteFile(filepath.Join(next, "new.txt"), []byte("new\n"), 0o644))

		_, err := (&MoveTool{Boundary: nativefixture.Boundary(t)}).Move(t.Context(),
			MoveInput{Pairs: []FilePair{{From: "next", To: "clone"}}, Directories: true}, tctx)
		testutil.FailErr(t, "move dir onto existing repository", err)
		if _, err := os.Lstat(filepath.Join(clone, ".git")); !os.IsNotExist(err) {
			t.Fatalf("replaced repository .git still present: %v", err)
		}
		if repoAsks != 1 {
			t.Errorf("repoAsks = %d, want 1", repoAsks)
		}
	})
}
