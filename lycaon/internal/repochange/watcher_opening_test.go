package repochange

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

// heldOpening is a platform that opens the watch of one root only once the test
// lets it.
type heldOpening struct {
	errorTestWatcher
	release func()
	opened  atomic.Int32
	closed  atomic.Int32
}

func (h *heldOpening) Close() error {
	h.closed.Add(1)
	return nil
}

func holdOpening(t *testing.T, held string) *heldOpening {
	t.Helper()
	gate := make(chan struct{})
	h := &heldOpening{
		errorTestWatcher: errorTestWatcher{events: make(chan fsnotify.Event), errors: make(chan error), resync: make(chan struct{})},
		release:          sync.OnceFunc(func() { close(gate) }),
	}
	factory := func(root string) PlatformWatcher {
		if root != held {
			return &errorTestWatcher{events: make(chan fsnotify.Event), errors: make(chan error), resync: make(chan struct{})}
		}
		h.opened.Add(1)
		<-gate
		return h
	}
	WatcherFactoryForTest.Store(&factory)
	t.Cleanup(func() { WatcherFactoryForTest.Store(nil) })
	t.Cleanup(h.release)
	return h
}

// A caller that gives up leaves while the platform still opens its watch. The
// watch then serves the next caller, and tells every observer that it opened, so
// that no change between is missed.
func TestACallerLeavesAWatchThatIsStillOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, other := t.TempDir(), t.TempDir()
		held := holdOpening(t, root)
		registry := newWatcherRegistry()
		t.Cleanup(registry.CloseAll)
		t.Cleanup(held.release)
		var openings atomic.Int32
		t.Cleanup(RegisterObserver(func(_ context.Context, event Event) {
			if _, opening := event.PureOpening(); opening && event.ProjectDir == root {
				openings.Add(1)
			}
		}))

		ctx, cancel := context.WithCancel(t.Context())
		first := make(chan error, 1)
		go func() { first <- registry.ensure(ctx, root, false) }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-first:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the caller left with %v, want its cancellation", err)
			}
		default:
			t.Fatal("the caller stays until the platform has opened the watch")
		}

		registry.Ensure(t.Context(), other)
		if !registry.Coverage(other).Watching || registry.Coverage(root).Watching {
			t.Fatal("one root's opening decides what another root's caller gets")
		}

		next := make(chan error, 1)
		go func() { next <- registry.ensure(t.Context(), root, false) }()
		synctest.Wait()
		held.release()
		testutil.FailErr(t, "join the opening", <-next)
		if coverage := registry.Coverage(root); !coverage.Watching || coverage.Opened.Value == 0 {
			t.Fatalf("the next caller has no watch with an opening cut: %+v", coverage)
		}
		testutil.WaitFor(t, "the opening is told", func() bool { return openings.Load() == 1 })
		if got := held.opened.Load(); got != 1 {
			t.Fatalf("the root was opened %d times, want once", got)
		}
	})
}

// A watch whose root, or whole registry, closes while it opens is closed and
// never registered, and closing waits for nothing its caller gave up on.
func TestAWatchClosedWhileOpeningIsNeverRegistered(t *testing.T) {
	for name, shut := range map[string]func(*testing.T, *streamLifetimes, func(context.Context) error, string){
		"root": func(_ *testing.T, lifetime *streamLifetimes, _ func(context.Context) error, root string) {
			lifetime.registry().CloseRoot(root)
		},
		"last engine": func(t *testing.T, _ *streamLifetimes, release func(context.Context) error, _ string) {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := release(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("release = %v, want the cancellation of its caller", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				held := holdOpening(t, root)
				var lifetime streamLifetimes
				release := lifetime.acquire()
				go lifetime.registry().Ensure(t.Context(), root)
				synctest.Wait()

				shut(t, &lifetime, release, root)
				held.release()
				synctest.Wait()
				if registry := lifetime.registry(); registry.Coverage(root).Watching || len(registry.openings) != 0 || len(registry.fences) != 0 {
					t.Fatal("the closed root kept its watch")
				}
				if opened, closed := held.opened.Load(), held.closed.Load(); opened != 1 || closed != 1 {
					t.Fatalf("streams opened %d, closed %d, want one of each", opened, closed)
				}
				testutil.FailErr(t, "release the engine", release(t.Context()))
			})
		})
	}
}
