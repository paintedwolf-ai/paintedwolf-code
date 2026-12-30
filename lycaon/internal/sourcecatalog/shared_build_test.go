package sourcecatalog

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

// queuedBuilds returns a catalog whose only admission slot is taken, the paths
// it walks in order, and the release of that slot.
func queuedBuilds(t *testing.T) (*Catalog, *[]string, func()) {
	t.Helper()
	catalog := New()
	catalog.Trees.broker = backgroundwork.New(map[backgroundwork.Resource]backgroundwork.Limits{
		backgroundwork.ResourceMetadata: {Total: 1},
	})
	walked := &[]string{}
	catalog.build = func(_ context.Context, roots []Root, _ walkPolicy) (Snapshot, error) {
		*walked = append(*walked, roots[0].Path+roots[0].Only)
		return Snapshot{State: StateReady, Roots: roots}, nil
	}
	release, err := catalog.Trees.broker.Acquire(t.Context(), backgroundwork.Request{
		Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
	})
	testutil.FailErr(t, "take the admission slot", err)
	return catalog, walked, release
}

// Nothing but a finished walk or a drain ends a queued build, so a refresh that
// nobody waits for still lands, however long the queue is and whatever else in
// the project shares its root ID.
func TestQueuedBackgroundBuildsAllSettle(t *testing.T) {
	dirs := []string{t.TempDir(), t.TempDir()}
	for i, dir := range dirs {
		for range i + 1 {
			repochange.Notify(t.Context(), repochange.Event{
				ProjectDir: dir, Kind: repochange.WorktreeChanged, Source: repochange.SourceMutation,
			})
		}
	}
	for _, queued := range []time.Duration{0, time.Minute, 24 * time.Hour} {
		t.Run(queued.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				catalog, _, release := queuedBuilds(t)
				roots := []Root{
					{ID: "root", Path: dirs[0]},
					{ID: "root", Path: dirs[0], Only: "one"},
					{ID: "root", Path: dirs[1]},
				}
				for _, root := range roots {
					catalog.CurrentSettled(t.Context(), "project", []Root{root})
					synctest.Wait()
				}
				time.Sleep(queued)
				release()
				synctest.Wait()
				for _, root := range roots {
					if got := catalog.held(rootKey("project", root), root); got.State != StateReady {
						t.Errorf("refresh of %s only=%q ended as %q", root.Path, root.Only, got.State)
					}
				}
			})
		})
	}
}

// A build is as urgent as the reads waiting for it now, whoever started it.
func TestQueuedBuildTakesTheUrgencyOfItsReaders(t *testing.T) {
	paths := []string{t.TempDir(), t.TempDir(), t.TempDir()}
	for reader := range paths {
		for _, starts := range []bool{false, true} {
			for _, leaves := range []bool{false, true} {
				t.Run(fmt.Sprintf("reader=%d/starts=%t/leaves=%t", reader, starts, leaves), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						catalog, walked, release := queuedBuilds(t)
						ctx, cancel := context.WithCancel(t.Context())
						defer cancel()
						done := make(chan error, 1)
						read := func() {
							go func() {
								_, err := readList(ctx, catalog, "project", []Root{{ID: "root", Path: paths[reader]}})
								done <- err
							}()
							synctest.Wait()
						}
						for i, dir := range paths {
							if starts && i == reader {
								read()
								continue
							}
							catalog.CurrentSettled(t.Context(), "project", []Root{{ID: "root", Path: dir}})
							synctest.Wait()
						}
						if !starts {
							read()
						}
						want := slices.Clone(paths)
						if leaves {
							cancel()
							if err := <-done; err == nil {
								t.Fatal("a read that left a cold root got an answer")
							}
						} else {
							want = append([]string{paths[reader]}, slices.Delete(want, reader, reader+1)...)
						}
						release()
						synctest.Wait()
						if !slices.Equal(*walked, want) {
							t.Errorf("walked %v, want %v", *walked, want)
						}
						if !leaves {
							testutil.FailErr(t, "read the joined build", <-done)
						}
					})
				})
			}
		}
	}
}
