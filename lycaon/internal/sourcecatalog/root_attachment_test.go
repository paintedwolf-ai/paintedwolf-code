package sourcecatalog

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"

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
