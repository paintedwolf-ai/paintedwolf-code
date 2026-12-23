package sourcecatalog

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// However a project's watch binding and the first walk are ordered, an
// unchanged root is walked whole once. Resyncs that report the watch opening
// arrive before, during and after that walk; a real change accepted during the
// walk still reaches the index as a delta.
func TestWatchOpeningOrdersWalkUnchangedRootOnce(t *testing.T) {
	for _, ordering := range []struct {
		name      string
		bindFirst bool
	}{{"project watch before walk", true}, {"walk before project watch", false}} {
		t.Run(ordering.name, func(t *testing.T) {
			c, root := indexFixture(t)
			c.Trees.watch = repochange.EnsureRoot
			for _, rel := range []string{"module_0/file_0.py", "module_0/file_1.py", "module_1/file_0.py", "module_1/file_1.py"} {
				writeIndexFile(t, root.Path, rel, "value = 1\n")
			}
			repochangetest.Acquire(t)
			t.Cleanup(repochange.RegisterObserver(c.observeRepoChange))
			deliver := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
			t.Cleanup(deliver)
			t.Cleanup(func() { repochange.CloseRoot(root.Path) })

			// The walk holds at its second module, after the first is walked.
			var mu sync.Mutex
			scans := map[string]int{}
			var order []string
			held, release := make(chan struct{}), make(chan struct{})
			releaseWalk := sync.OnceFunc(func() { close(release) })
			t.Cleanup(releaseWalk)
			c.Directories.onScanDirectory = func(rootPath, dir string) {
				if rootPath != root.Path {
					return
				}
				mu.Lock()
				scans[dir]++
				if scans[dir] == 1 {
					order = append(order, dir)
				}
				hold := len(order) == 3 && scans[dir] == 1 && dir == order[2]
				mu.Unlock()
				if hold {
					close(held)
					<-release
				}
			}
			// A project binding resyncs a root its watch did not yet cover.
			bindProject := func() {
				uncovered := !repochange.Coverage(root.Path).Complete
				repochange.EnsureRoot(t.Context(), root.Path)
				if uncovered {
					repochange.NotifyCoverageResync(t.Context(), root.Path)
				}
			}

			if ordering.bindFirst {
				bindProject()
			}
			_, _, err := c.Trees.OpenIndex(t.Context(), "p", root, 0)
			testutil.FailErr(t, "start the first walk", err)
			<-held
			if !ordering.bindFirst {
				bindProject()
			}
			mu.Lock()
			walked, holding := order[1], order[2]
			mu.Unlock()
			// The walk already listed this directory, so only a delta can add the file.
			added := walked + "/added.py"
			writeIndexFile(t, root.Path, added, "value = 2\n")
			repochange.NotifyWorktreeChangesDebouncedWithCause(t.Context(), root.Path,
				[]repochange.WorktreeChange{{Path: added, Kind: repochange.WorktreeChangeStructural}}, repochange.SourceMutation, repochange.CauseMutationEvent)
			deliver()
			releaseWalk()
			waitIndex(t, c, root)
			repochange.NotifyCoverageResync(t.Context(), root.Path)
			reader := waitIndex(t, c, root)

			if paths := indexedPaths(t, reader, FileScope{}); !slices.Contains(paths, added) {
				t.Fatalf("change during the walk was not applied: %v", paths)
			}
			mu.Lock()
			defer mu.Unlock()
			if scans["."] != 1 || scans[holding] != 1 {
				t.Fatalf("unchanged directories were read %d (root) and %d (%s) times; want one whole-tree walk", scans["."], scans[holding], holding)
			}
		})
	}
}
