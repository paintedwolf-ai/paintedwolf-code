package sourcecatalog

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
)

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
