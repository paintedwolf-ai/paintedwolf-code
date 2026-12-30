package workspace

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/testutil"
)

// loseCheckpoint removes the last checkpoint of a branch from its store and returns its name.
func loseCheckpoint(t *testing.T, root string) string {
	t.Helper()
	storeDir, id, ok := BranchCheckpoint(root)
	if !ok {
		t.Fatal("the branch names no checkpoint")
	}
	testutil.FailErr(t, "lose the checkpoint", os.RemoveAll(filepath.Join(storeDir, "checkpoints", id)))
	return id
}

func only(id string) SettledCheckpoint { return func(other string) bool { return other == id } }

// A checkpoint that is gone still names the result the tree holds, before and after a restart
// published the tree again. Only a branch that never published holds nothing.
func TestALostCheckpointStillNamesWhatTheBranchHolds(t *testing.T) {
	source, branches := materializedSource(t), t.TempDir()
	mgr := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	binding, err := mgr.CreateWorkerWorkspace(t.Context(), source, "lane")
	testutil.FailErr(t, "create", err)
	root := binding.Root
	if start, err := RoundStart(root, only("")); err != nil || len(start) != 0 {
		t.Fatalf("a branch that never published starts from %v, %v", start, err)
	}
	edit := func(content string) {
		testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(root, "main.go"), []byte(content), 0o644))
		_, err := PublishBranchCheckpoint(t.Context(), root)
		testutil.FailErr(t, "publish", err)
	}
	edit("package first\n")
	held := loseCheckpoint(t, root)
	if start, err := RoundStart(root, only(held)); err != nil || !slices.Equal(start, []string{held}) {
		t.Fatalf("starts from %v, %v; want %s", start, err, held)
	}
	if start, err := RoundStart(root, only("another")); err == nil {
		t.Fatalf("an unsettled checkpoint that is gone answered %v", start)
	}

	// Nothing in memory crosses a restart, which publishes a tree whose checkpoint is gone again.
	releaseBranchClaimState(root)
	sharedBranchViews.Delete(filepath.Clean(root))
	next := newMaterializedManager(t, branches, platform.NewSelector(platform.Config{}), nil)
	_, err = next.RecoverWorkerViews(t.Context())
	testutil.FailErr(t, "startup recovery", err)
	if _, again, ok := BranchCheckpoint(root); !ok || again == held {
		t.Fatalf("the tree was not published again: %s", again)
	}
	if start, err := RoundStart(root, only(held)); err != nil || !slices.Equal(start, []string{held}) {
		t.Fatalf("after the restart it starts from %v, %v; want %s", start, err, held)
	}
}
