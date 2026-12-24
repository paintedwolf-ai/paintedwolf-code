package gitstate

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
)

// MutationObserver brackets a live Git effect while its repository lease is held.
// Finishing records observations even when the effect failed.
type MutationObserver func(context.Context, string, []string) (func(context.Context) error, error)

type (
	mutationObserverKey struct{}
	unrecordedKey       struct{}
	changingKey         struct{}
)

func WithMutationObserver(ctx context.Context, observer MutationObserver) context.Context {
	return context.WithValue(ctx, mutationObserverKey{}, observer)
}

// OnUnrecorded hears of a change that happened while recording it failed. The
// change stands and is no failure of the operation; the next observation adds
// it to the history without its author.
func OnUnrecorded(ctx context.Context, report func(error)) context.Context {
	return context.WithValue(ctx, unrecordedKey{}, report)
}

// Effect is the permission to change a repository and the context the change
// runs with. Only this package makes one, so a changing Git command cannot run
// under a request by mistake.
type Effect struct{ lifetime }

type lifetime = context.Context

// Rehearse permits changes to a private copy or index, which nobody misses when
// the request ends halfway.
func Rehearse(ctx context.Context) Effect { return Effect{ctx} }

// Changing reports that ctx belongs to a change that has begun. Nothing may cut
// its Git commands short, a time limit included.
func Changing(ctx context.Context) bool {
	changing, _ := ctx.Value(changingKey{}).(bool)
	return changing
}

// Change names a change that has begun.
type Change struct {
	// Command is the Git command a person knows it by, without "git".
	Command string
	Dir     string
}

// running are the changes of this process that have begun, and who hears when
// the first begins and the last ends.
var running = struct {
	sync.Mutex
	next      uint64
	changes   map[uint64]Change
	idle      chan struct{}
	listeners map[uint64]func(changing bool)
}{changes: map[uint64]Change{}, listeners: map[uint64]func(bool){}}

func changeBegan(change Change) (ended func()) {
	running.Lock()
	defer running.Unlock()
	running.next++
	id := running.next
	running.changes[id] = change
	if len(running.changes) == 1 {
		running.idle = make(chan struct{})
		tellListeners(true)
	}
	return func() {
		running.Lock()
		defer running.Unlock()
		if delete(running.changes, id); len(running.changes) == 0 {
			tellListeners(false)
			close(running.idle)
		}
	}
}

func tellListeners(changing bool) {
	for _, listener := range running.listeners {
		listener(changing)
	}
}

// Listen calls hear before the first change begins and after the last ends,
// and at once when one is running. hear must not begin a change.
func Listen(hear func(changing bool)) (stop func()) {
	running.Lock()
	defer running.Unlock()
	running.next++
	id := running.next
	running.listeners[id] = hear
	if len(running.changes) > 0 {
		hear(true)
	}
	return func() {
		running.Lock()
		defer running.Unlock()
		delete(running.listeners, id)
	}
}

// Running lists the changes that have begun, the oldest first, and a channel
// that closes when none is left. The channel is nil when none is running.
func Running() ([]Change, <-chan struct{}) {
	running.Lock()
	defer running.Unlock()
	if len(running.changes) == 0 {
		return nil, nil
	}
	changes := make([]Change, 0, len(running.changes))
	for _, id := range slices.Sorted(maps.Keys(running.changes)) {
		changes = append(changes, running.changes[id])
	}
	return changes, running.idle
}

// BeginMutation is the point after which a change to a repository runs to its
// end. The caller holds the lease and has made every check that can still
// refuse. A request that ended before this changes nothing. The effect outlives
// the request, so nothing after this uses the request's context: a change
// stopped halfway leaves states Git cannot take back. The engine waits for it
// before it ends.
//
// Defer finish; it records the change in the history.
func BeginMutation(ctx context.Context, change Change, paths []string) (effect Effect, finish func(), err error) {
	// Counted before the check: an engine that ends its requests and then sees
	// no change running can rely on none beginning.
	ended := changeBegan(change)
	defer func() {
		if err != nil {
			ended()
		}
	}()
	if err := ctx.Err(); err != nil {
		return Effect{}, nil, err
	}
	effect = Effect{context.WithValue(context.WithoutCancel(ctx), changingKey{}, true)}
	observer, ok := ctx.Value(mutationObserverKey{}).(MutationObserver)
	if !ok {
		return effect, ended, nil
	}
	record, err := observer(ctx, change.Dir, paths)
	if err != nil {
		return Effect{}, nil, err
	}
	return effect, func() {
		defer ended()
		err := record(effect)
		if err == nil {
			return
		}
		slog.WarnContext(effect, "git change is not in the source history", "err", err)
		if report, ok := ctx.Value(unrecordedKey{}).(func(error)); ok {
			report(err)
		}
	}, nil
}
