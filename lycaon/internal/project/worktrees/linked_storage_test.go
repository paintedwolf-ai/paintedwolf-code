package worktrees_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/project/worktrees"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestAMissingWorktreeOfLinkedStorageKeepsItsIdentity(t *testing.T) {
	t.Parallel()
	base, source := initGitFixture(t)
	dir, worktree := filepath.Join(base, "workdir"), filepath.Join(base, "worktree")
	gittest.NewWorkdir(t, source, dir)
	runGitCmd(t, dir, "worktree", "add", "-q", "-b", "work", worktree)
	spec := worktrees.RepoSpec{ProjectID: testdbseed.DefaultProjectID, RepoID: git.DeriveRepoID(dir), Toplevel: dir}
	inv := worktrees.New(openInventoryStore(t, dir), worktrees.Options{})
	items, err := inv.Read(t.Context(), spec)
	testutil.FailErr(t, "read", err)
	before, ok := findCheckoutByPath(items, worktree)
	if !ok || !before.Available {
		t.Fatalf("worktree = %+v, %t", before, ok)
	}
	testutil.FailErr(t, "remove folder", os.RemoveAll(worktree))
	for range 2 {
		items, err := inv.Refresh(t.Context(), spec)
		testutil.FailErr(t, "refresh", err)
		if after, ok := findCheckoutByPath(items, worktree); !ok || after.Available || after.ID != before.ID {
			t.Fatalf("missing worktree = %+v, %t, want %s", after, ok, before.ID)
		}
	}
}

// Checkouts that share their storage are repositories of their own in the inventory.
func TestWorkInLinkedStorageBelongsToItsOwnCheckout(t *testing.T) {
	t.Parallel()
	for name, attached := range map[string]bool{"only the source is attached": false, "both are attached": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base, source := initGitFixture(t)
			dir := filepath.Join(base, "workdir")
			gittest.NewWorkdir(t, source, dir)
			sqlDB := openInventoryStore(t, source)
			if attached {
				testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-workdir", dir)
			}
			seedActorSessions(t, sqlDB, "chat")
			outcome, err := worktrees.New(sqlDB, worktrees.Options{}).RecordUsage(t.Context(), worktrees.UsageInput{
				ProjectID: testdbseed.DefaultProjectID, TargetPath: dir, RootSessionID: "chat", ActorSessionID: "chat",
				ActivityID: "activity", Relation: tools.CheckoutUsageUsed,
			})
			testutil.FailErr(t, "record", err)
			if outcome.Recorded != attached || attached && outcome.RepoSpec.Toplevel != dir {
				t.Fatalf("recorded = %+v", outcome)
			}
		})
	}
}
