package sourcecatalog

import (
	"context"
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
			seeds := []string{"module_0/file_0.py", "module_0/file_1.py", "module_1/file_0.py", "module_1/file_1.py"}
			for _, rel := range seeds {
				writeIndexFile(t, root.Path, rel, "value = 1\n")
			}
			repochangetest.Acquire(t)
			// The root and module entries themselves also predate watch registration.
			setup := append([]string{".", "module_0", "module_1"}, seeds...)
			t.Cleanup(repochange.RegisterObserver(func(ctx context.Context, event repochange.Event) {
				// FSEvents can report pre-watch writes together with the
				// actual addition. Only the fixture knows these exact paths
				// were neither created nor removed during the walk. Retain
				// all content invalidation, epochs and coverage resyncs.
				if event.ProjectDir == root.Path && event.Source == repochange.SourceWatcher && event.Kind == repochange.WorktreeChanged {
					event.Changes = slices.Clone(event.Changes)
					for i, change := range event.Changes {
						if change.Kind == repochange.WorktreeChangeStructural && slices.Contains(setup, change.Path) {
							event.Changes[i].Kind = repochange.WorktreeChangeContent
						}
					}
				}
				c.observeRepoChange(ctx, event)
			}))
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
			// Keep the mutation distinct from pending native watcher batches.
			// Include a replay of setup writes in a mixed watcher batch too.
			fromWatcher := walked + "/watcher.py"
			writeIndexFile(t, root.Path, fromWatcher, "value = 3\n")
			repochange.Notify(t.Context(), repochange.Event{
				ProjectDir: root.Path, Kind: repochange.WorktreeChanged, Source: repochange.SourceMutation,
				Changes: []repochange.WorktreeChange{{Path: added, Kind: repochange.WorktreeChangeStructural}},
			})
			repochange.Notify(t.Context(), repochange.Event{
				ProjectDir: root.Path, Kind: repochange.WorktreeChanged, Source: repochange.SourceWatcher,
				Changes: []repochange.WorktreeChange{
					{Path: ".", Kind: repochange.WorktreeChangeStructural},
					{Path: holding, Kind: repochange.WorktreeChangeStructural},
					{Path: holding + "/file_0.py", Kind: repochange.WorktreeChangeStructural},
					{Path: fromWatcher, Kind: repochange.WorktreeChangeStructural},
				},
			})
			deliver()
			releaseWalk()
			waitIndex(t, c, root)
			repochange.NotifyCoverageResync(t.Context(), root.Path)
			reader := waitIndex(t, c, root)

			if paths := indexedPaths(t, reader, FileScope{}); !slices.Contains(paths, added) || !slices.Contains(paths, fromWatcher) {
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

func TestWatcherRestartInvalidatesChangesFromTheUnwatchedInterval(t *testing.T) {
	root := Root{ID: "root", Path: t.TempDir()}
	writeCatalogFile(t, root.Path, "first.txt")
	start := func() func(context.Context) error {
		release := repochange.AcquireWatcherLifetime()
		t.Cleanup(func() {
			if err := release(context.Background()); err != nil {
				t.Errorf("release watcher lifetime: %v", err)
			}
		})
		repochange.EnsureRoot(t.Context(), root.Path)
		testutil.WaitFor(t, "root watch is complete", func() bool { return repochange.Coverage(root.Path).Complete })
		return release
	}
	release := start()
	catalog := Process()
	first := settledSnapshot(t, catalog, root)
	if _, settled := catalog.CurrentSettled(t.Context(), "p", []Root{root}); !settled {
		t.Fatal("initial catalog was not settled")
	}
	testutil.FailErr(t, "retire watcher lifetime", release(t.Context()))
	writeCatalogFile(t, root.Path, "second.txt")
	start()
	if _, settled := catalog.CurrentSettled(t.Context(), "p", []Root{root}); settled {
		t.Fatal("reopened stream certified the catalog from before the unwatched interval")
	}
	next := settledSnapshot(t, catalog, root)
	if next.Revision == first.Revision {
		t.Fatal("watcher restart did not publish the changed tree")
	}
}
