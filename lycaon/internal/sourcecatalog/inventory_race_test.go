package sourcecatalog

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A structure demand reads the inventory state while a pass starts. The pass
// holds until the demand's wake token is queued. A channel's length adds no
// ordering, where a receive or lock would order the accesses and hide a
// missing store lock, so only that lock orders the demand's read before the
// pass marks itself running.
func TestStructureDemandAndInventoryPassStartShareTheStoreLock(t *testing.T) {
	catalog, root := indexFixture(t)
	armed := make(chan struct{})
	woken := make(chan struct{})
	var expired <-chan time.Time
	if deadline, ok := testutil.WaitDeadline(t); ok {
		expire := time.NewTimer(time.Until(deadline))
		t.Cleanup(func() { expire.Stop() })
		expired = expire.C
	}
	var once sync.Once
	var store *indexStore
	catalog.Directories.onInventoryWake = func(string) {
		select {
		case <-armed:
		default:
			return
		}
		once.Do(func() {
			close(woken)
			poll := time.NewTicker(time.Millisecond)
			defer poll.Stop()
			for len(store.inventory.wake) == 0 {
				select {
				case <-poll.C:
				case <-t.Context().Done():
					return
				case <-expired:
					t.Errorf("the structure demand queued no inventory wake by the test deadline")
					return
				}
			}
		})
	}
	writeIndexFile(t, root.Path, "known.txt", "known")
	testutil.FailErr(t, "finish initial inventory", catalog.Directories.AwaitNavigation(t.Context(), "p", root))
	var err error
	store, err = catalog.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "get initialized store", err)
	writeIndexFile(t, root.Path, "new/nested/file.txt", "new")
	store.fenceObservationSubtree(".")
	_, err = catalog.Directories.ObserveDirectory(t.Context(), "p", root, ".", DirectoryRead{})
	testutil.FailErr(t, "publish newly discovered directory", err)

	close(armed)
	select {
	case store.inventory.wake <- struct{}{}:
	default:
	}
	testutil.AwaitClosed(t, "inventory pass admitted", woken)
	testutil.FailErr(t, "prepare root while the pass starts", catalog.observeSubtree(t.Context(), "p", root, "."))
	complete, err := store.subtreeComplete(t.Context(), ".")
	testutil.FailErr(t, "read completed recursive coverage", err)
	if !complete {
		t.Fatal("structure demand returned before its pass covered new descendants")
	}
}

// Drain and a concurrent root build reach the same build records. Nothing else
// orders them, so the catalog lock alone keeps Drain from reading a record the
// build is writing, and no build outlives the final Drain.
func TestDrainAndConcurrentRootBuildShareTheCatalogLock(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	c := New()
	root := Root{ID: "drain-build", Path: t.TempDir()}
	writeIndexFile(t, root.Path, "src/a.go", "package a")
	built := make(chan struct{})
	go func() {
		defer close(built)
		_, _ = c.Snapshot(t.Context(), "p", []Root{root})
	}()
	testutil.FailErr(t, "drain during build", c.Drain(context.Background()))
	testutil.AwaitClosed(t, "root build request returns", built)
	testutil.FailErr(t, "drain after build", c.Drain(context.Background()))
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.records) == 0 {
		t.Fatal("the concurrent request claimed no root build")
	}
	for key, rec := range c.records {
		if rec.building {
			t.Fatalf("record %s is still building after Drain", key)
		}
	}
}
