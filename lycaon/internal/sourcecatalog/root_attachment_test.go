package sourcecatalog

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
)

// A new store opens its root's watch only while a registered authority
// attaches the root; with no authority registered, every root is watched.
func TestNewStoreWatchesOnlyAttachedRoots(t *testing.T) {
	c := New().Trees
	c.treeDir = t.TempDir()
	var mu sync.Mutex
	var watched []string
	c.watch = func(_ context.Context, root string) {
		mu.Lock()
		watched = append(watched, root)
		mu.Unlock()
	}
	attached := Root{ID: "attached", Path: t.TempDir()}
	detached := Root{ID: "detached", Path: t.TempDir()}
	unknown := Root{ID: "unknown", Path: t.TempDir()}
	refusing := c.SetAttachments(func(context.Context, string) (bool, error) { return false, errors.New("registry closed") })
	release := c.SetAttachments(func(_ context.Context, root string) (bool, error) { return root == attached.Path, nil })

	for _, root := range []Root{attached, detached} {
		_, err := c.indexStore(t.Context(), "p", root)
		testutil.FailErr(t, "open "+root.ID, err)
	}
	release()
	refusing()
	_, err := c.indexStore(t.Context(), "p", unknown)
	testutil.FailErr(t, "open without an authority", err)

	mu.Lock()
	defer mu.Unlock()
	if want := []string{attached.Path, unknown.Path}; !slices.Equal(watched, want) {
		t.Fatalf("watched roots = %v, want %v", watched, want)
	}
}

func TestRootRetirementWaitsForOpeningWatch(t *testing.T) {
	root := Root{ID: "root", Path: t.TempDir()}
	synctest.Test(t, func(t *testing.T) {
		c := New().Trees
		opening, proceed := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(proceed) })
		defer release()
		c.watch = func(context.Context, string) { close(opening); <-proceed }
		opened := make(chan error, 1)
		go func() { opened <- c.watchNewIndexRoot(t.Context(), "project", root, "index") }()
		<-opening
		retired := make(chan error, 1)
		go func() { retired <- c.ReleaseTreeRoot(t.Context(), root.Path) }()
		synctest.Wait()
		select {
		case err := <-retired:
			t.Fatalf("retirement finished before watch opening: %v", err)
		default:
		}
		release()
		testutil.FailErr(t, "open watch", <-opened)
		testutil.FailErr(t, "retire root", <-retired)
	})
}

func TestRetiringBindingIsScopedToAttachment(t *testing.T) {
	c := New().Trees
	c.treeDir = t.TempDir()
	root := Root{ID: "root", Path: t.TempDir()}
	first, err := c.indexStore(t.Context(), "departing", root)
	testutil.FailErr(t, "open departure", err)
	survivor, err := c.indexStore(t.Context(), "staying", root)
	testutil.FailErr(t, "open survivor", err)
	release, err := c.FenceBindings(t.Context(), "departing", []string{root.Path})
	testutil.FailErr(t, "fence binding", err)
	if _, err := c.indexStore(t.Context(), "departing", root); !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("fenced binding admitted new work: %v", err)
	}
	if _, err := first.retainGeneration(0, true); !errors.Is(err, pagedview.ErrExpired) {
		t.Fatalf("stale store admitted new pin: %v", err)
	}
	active, err := c.indexStore(t.Context(), "staying", root)
	testutil.FailErr(t, "shared active binding", err)
	if active != survivor {
		t.Fatal("shared store was retired")
	}
	release()
	release()
	replacement, err := c.indexStore(t.Context(), "departing", root)
	testutil.FailErr(t, "restore aborted binding", err)
	if replacement == first {
		t.Fatal("old incarnation reused")
	}
}

func TestRetiringBindingLetsSharedProjectRunDuringWriterDrain(t *testing.T) {
	c := New().Trees
	c.treeDir = t.TempDir()
	root := Root{ID: "shared", Path: t.TempDir()}
	a, err := c.indexStore(t.Context(), "A", root)
	testutil.FailErr(t, "open A", err)
	releaseWriter, err := a.writer.Write(t.Context(), a.writable)
	testutil.FailErr(t, "admit writer A", err)
	finishWriter := sync.OnceFunc(releaseWriter)
	defer finishWriter()
	done := make(chan error, 1)
	go func() {
		resume, err := c.FenceBindings(t.Context(), "A", []string{root.Path})
		if err == nil {
			resume()
		}
		done <- err
	}()
	testutil.WaitFor(t, "departing binding is fenced", func() bool { a.mu.Lock(); defer a.mu.Unlock(); return a.retired })
	b, err := c.indexStore(t.Context(), "B", root)
	testutil.FailErr(t, "open B while A still draining", err)
	pin, err := b.retainGeneration(0, true)
	testutil.FailErr(t, "pin B while A still draining", err)
	pin.Release()
	finishWriter()
	testutil.FailErr(t, "finish writer drain", <-done)
}
