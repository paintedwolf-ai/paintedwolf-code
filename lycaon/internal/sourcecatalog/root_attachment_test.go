package sourcecatalog

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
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
