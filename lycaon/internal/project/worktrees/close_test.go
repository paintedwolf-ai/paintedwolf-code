package worktrees_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/project/worktrees"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// heldLister keeps each listing running until its context ends.
type heldLister struct {
	entered chan struct{}
	calls   atomic.Int32
	ended   atomic.Int32
}

func (l *heldLister) ListWorktrees(ctx context.Context, _ string) ([]git.WorktreeEntry, error) {
	l.calls.Add(1)
	l.entered <- struct{}{}
	<-ctx.Done()
	l.ended.Add(1)
	return nil, ctx.Err()
}

func TestCloseEndsAScheduledRefreshAndRefusesLaterOnes(t *testing.T) {
	t.Parallel()
	_, primary := initGitFixture(t)
	spec := worktrees.RepoSpec{
		ProjectID: testdbseed.DefaultProjectID, RepoID: git.DeriveRepoID(primary), Toplevel: primary,
	}
	lister := &heldLister{entered: make(chan struct{}, 1)}
	inv := worktrees.New(openInventoryStore(t, primary), worktrees.Options{Git: lister})

	inv.ScheduleRefresh(t.Context(), spec)
	testutil.Receive(t, "the scheduled refresh lists worktrees", lister.entered)
	testutil.FailErr(t, "close inventory", inv.Close(t.Context()))
	if lister.ended.Load() != 1 {
		t.Fatal("the scheduled refresh was still running when the inventory had closed")
	}

	inv.ScheduleRefresh(t.Context(), spec)
	if _, err := inv.Read(t.Context(), spec); !errors.Is(err, context.Canceled) {
		t.Fatalf("read from a closed inventory = %v, want context.Canceled", err)
	}
	if calls := lister.calls.Load(); calls != 1 {
		t.Fatalf("worktree listings = %d, want only the one before the close", calls)
	}
}
