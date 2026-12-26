package privategit

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestIncompleteGitWalkKeepsUnpublishedWork(t *testing.T) {
	trunk := t.TempDir()
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(trunk, "draft"), []byte("original"), 0600))
	gittest.InitCommit(t, trunk, "initial")
	mgr := newTestManager(t, t.TempDir())
	core := newMountedViewWithManager(t, mgr, "interrupted", trunk)
	path := layeredfs.QualifiedPath{RootID: "primary", Rel: "draft"}
	_, err := core.WriteFile(path, []byte("unpublished"), 0600)
	testutil.FailErr(t, "edit", err)
	tree, finish, managed, err := PrepareManagerViewOperation(t.Context(), mgr, trunk, "worker-interrupted")
	testutil.FailErr(t, "enter view", err)
	if !managed || tree == trunk {
		t.Fatal("expected a private worktree")
	}
	testutil.FailErr(t, "move worktree away before synchronization", os.Rename(tree, tree+".away"))
	syncErr := finish()
	testutil.FailErr(t, "bring the same worktree back", os.Rename(tree+".away", tree))
	if syncErr == nil {
		t.Error("synchronization succeeded without reading the worktree")
	}
	if got, err := core.ReadFile(path); err != nil || string(got) != "unpublished" {
		t.Fatalf("worker edit after an incomplete walk = %q, %v", got, err)
	}
}
