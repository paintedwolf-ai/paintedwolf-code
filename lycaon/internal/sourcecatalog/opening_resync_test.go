package sourcecatalog

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A project binds its root watcher before the first walk. The watcher's
// opening resync is accepted before that walk starts and delivered while it
// runs, so the walk already reflects it: an unchanged root is walked once.
func TestOpeningWatchResyncDuringFirstWalkWalksOnce(t *testing.T) {
	c, root := indexFixture(t)
	for _, rel := range []string{"module_0/file_0.py", "module_0/file_1.py", "module_1/file_0.py", "module_1/file_1.py"} {
		writeIndexFile(t, root.Path, rel, "value = 1\n")
	}
	repochangetest.Acquire(t)
	t.Cleanup(repochange.RegisterObserver(c.observeRepoChange))
	deliver := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
	t.Cleanup(deliver)

	var rootWalks atomic.Int64
	walking, release := make(chan struct{}), make(chan struct{})
	releaseWalk := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseWalk)
	c.Directories.onScanDirectory = func(rootPath, dir string) {
		if rootPath != root.Path || dir != "." {
			return
		}
		if rootWalks.Add(1) == 1 {
			close(walking)
			<-release
		}
	}

	repochange.EnsureRoot(t.Context(), root.Path)
	t.Cleanup(func() { repochange.CloseRoot(root.Path) })
	_, _, err := c.Trees.OpenIndex(t.Context(), "p", root, 0)
	testutil.FailErr(t, "start the first walk", err)
	<-walking
	deliver()
	releaseWalk()
	waitIndex(t, c, root)

	if walks := rootWalks.Load(); walks != 1 {
		t.Fatalf("unchanged root was walked %d times; want 1", walks)
	}
}
