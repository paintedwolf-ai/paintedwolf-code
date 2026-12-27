package sourcecatalog

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRootRetirementWaitsForOpeningWatch(t *testing.T) {
	root := Root{ID: "root", Path: t.TempDir()}
	synctest.Test(t, func(t *testing.T) {
		c := New().Trees
		opening, proceed := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(proceed) })
		defer release()
		c.watch = func(context.Context, string) error { close(opening); <-proceed; return nil }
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

// An index that opened without its watch would never ask for one again.
func TestIndexWaitsForAnAnswerAboutItsWatch(t *testing.T) {
	c, root := indexFixture(t)
	unreadable := errors.New("registry closed")
	answer, asked := unreadable, 0
	c.Trees.watch = func(context.Context, string) error { asked++; return answer }
	if _, _, err := c.Trees.OpenIndex(t.Context(), "p", root, 0); !errors.Is(err, unreadable) {
		t.Fatalf("index opened without its watch: %v", err)
	}
	answer = nil
	_, _, err := c.Trees.OpenIndex(t.Context(), "p", root, 0)
	testutil.FailErr(t, "open index once the registry can be read", err)
	waitIndex(t, c, root)
	if asked != 2 {
		t.Fatalf("watch was asked for %d times, want once per attempt", asked)
	}
}

func TestRetiringBindingIsScopedToAttachment(t *testing.T) {
	c := New().Trees
	c.treeDir = t.TempDir()
	t.Cleanup(func() { testutil.FailErr(t, "drain tree stores", c.Drain(context.Background())) })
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
	t.Cleanup(func() { testutil.FailErr(t, "drain tree stores", c.Drain(context.Background())) })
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

func TestRootReleaseJoinsIndexBeforeRetiringDeclarations(t *testing.T) {
	catalog, root := indexFixture(t)
	writeDeclFile(t, root.Path, "a.go", "DECL function Held\n")
	t.Cleanup(repochange.SetAttachments(func(context.Context, string) (bool, error) { return true, nil }))
	trees := catalog.Trees
	trees.SetDeclarationExtractor(&stubDeclExtractor{version: "test-v1"})
	store, err := trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "open tree", err)

	// Hold final publication between coverage notification and warmAttached.
	published, proceed := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(proceed) })
	defer resume()
	store.mu.Lock()
	store.diagBeforeAdmit = sync.OnceFunc(func() { close(published); <-proceed })
	store.mu.Unlock()
	reader := waitIndex(t, catalog, root)
	testutil.FailErr(t, "close reader", reader.Close())
	testutil.AwaitClosed(t, "tree publication", published)

	manager := trees.declManager()
	started, stopped := make(chan struct{}), make(chan struct{})
	manager.Warm(t.Context(), rootKey("p", root), "p", root.ID, root.Path, nil, func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		close(stopped)
	})
	testutil.AwaitClosed(t, "declarations in flight", started)
	joining := &structuralWaitingContext{Context: t.Context(), waiting: make(chan struct{})}
	retired := make(chan error, 1)
	go func() { retired <- trees.ReleaseTreeRoot(joining, root.Path) }()
	testutil.AwaitClosed(t, "retirement joining the tree walk", joining.waiting)
	select {
	case <-stopped:
		t.Error("declarations retired while the tree could still request a warm")
	default:
	}
	resume()
	testutil.FailErr(t, "release tree", <-retired)
	select {
	case <-stopped:
	default:
		t.Error("declaration warm survived root retirement")
	}
	if files := manager.OpenFiles(); len(files) != 0 {
		t.Errorf("late warm reopened declaration stores: %v", files)
	}
}
