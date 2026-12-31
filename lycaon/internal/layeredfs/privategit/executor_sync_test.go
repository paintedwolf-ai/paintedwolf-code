package privategit

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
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

func TestWorkerGitRetainsTheIndexAfterAnAgentCommand(t *testing.T) {
	trunk := t.TempDir()
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(trunk, "draft"), []byte("original"), 0600))
	gittest.InitCommit(t, trunk, "initial")
	mgr := newTestManager(t, t.TempDir())
	target := t.TempDir()
	_, err := mgr.InitializeMaterializedSeed(t.Context(), MaterializedSeedConfig{
		ViewID: "retention", WorkerID: "worker-retention", TrunkDir: trunk, TargetDir: target,
	})
	testutil.FailErr(t, "materialize worker folder", err)
	t.Cleanup(func() { _ = mgr.ReleaseView("retention") })
	_, finish, _, err := PrepareManagerViewOperation(t.Context(), mgr, target, "worker-retention")
	testutil.FailErr(t, "initialize repository", err)
	testutil.FailErr(t, "retain initial state", finish())
	ctx := gitexec.AgentEntry(t.Context())
	tree, finish, _, err := PrepareManagerViewOperation(ctx, mgr, target, "worker-retention")
	testutil.FailErr(t, "enter initialized worker repository", err)
	testutil.FailErr(t, "edit index input", os.WriteFile(filepath.Join(tree, "draft"), []byte("staged"), 0600))
	gittest.Run(t, tree, "add", "draft")
	testutil.FailErr(t, "retain worker changes", finish())
	if got := gittest.Run(t, tree, "show", ":draft"); got != "staged" {
		t.Fatalf("index after retention = %q", got)
	}
	if got := gittest.Run(t, trunk, "show", ":draft"); got != "original" {
		t.Fatalf("project index changed to %q", got)
	}
}
