//go:build integration

package repochange_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Deleting a reflog entry leaves HEAD, the branch and the index unchanged.
// Every checkout reading that log must still hear of it.
func TestGitReflogChangeReachesEachCheckoutReadingTheLog(t *testing.T) {
	t.Cleanup(func() { repochange.ResetDebouncerForTest(context.Background()) })
	repochangetest.Acquire(t)
	source := canonicalTestDir(t, t.TempDir())
	gittest.Init(t, source)
	for _, subject := range []string{"first", "second", "third"} {
		gittest.Run(t, source, "commit", "--allow-empty", "-m", subject)
	}
	checkout := func() string {
		root := filepath.Join(canonicalTestDir(t, t.TempDir()), "checkout")
		gittest.NewWorkdir(t, source, root)
		logs := filepath.Join(root, ".git", "logs")
		testutil.FailErr(t, "set private logs aside", os.Rename(logs, logs+".private"))
		testutil.FailErr(t, "share logs", os.Symlink(filepath.Join(source, ".git", "logs"), logs))
		return root
	}
	first, second := checkout(), checkout()
	latest := func(dir string) string {
		return gittest.Run(t, dir, "reflog", "show", "-1", "--format=%H", "HEAD")
	}
	watch := func(dir string) *atomic.Int32 {
		var moved atomic.Int32
		t.Cleanup(repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
			if event.ProjectDir == dir && event.Kind == repochange.HeadMoved {
				moved.Add(1)
			}
		}))
		ensureLiveRoot(t, dir)
		return &moved
	}
	a, b := watch(first), watch(second)
	remove := func(dir string) {
		before := latest(dir)
		gittest.Run(t, dir, "reflog", "delete", "HEAD@{0}")
		if after := latest(source); after == "" || before == after || after != latest(second) {
			t.Fatalf("Git saw different histories after deleting an entry through %s", dir)
		}
	}
	remove(first)
	waitForRefEvent(t, "both checkouts notice a reflog edit", 15*time.Second,
		func() bool { return a.Load() > 0 && b.Load() > 0 },
		func() string { return fmt.Sprintf("first=%d second=%d", a.Load(), b.Load()) })
	repochange.CloseRoot(first)
	prior := b.Load()
	remove(second)
	waitForRefEvent(t, "the surviving checkout notices a second edit", 15*time.Second,
		func() bool { return b.Load() > prior },
		func() string { return fmt.Sprintf("before=%d after=%d", prior, b.Load()) })
}
