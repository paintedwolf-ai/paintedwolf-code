package gitstate

import (
	"context"
	"log/slog"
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

// running counts the changes of this process that have begun.
var running = struct {
	sync.Mutex
	changes int
	idle    chan struct{}
}{}

func changeBegan() {
	running.Lock()
	defer running.Unlock()
	if running.changes++; running.changes == 1 {
		running.idle = make(chan struct{})
	}
}

func changeEnded() {
	running.Lock()
	defer running.Unlock()
	if running.changes--; running.changes == 0 {
		close(running.idle)
	}
}

// Running returns a channel that closes when no change is running any more, or
// nil when none is.
func Running() <-chan struct{} {
	running.Lock()
	defer running.Unlock()
	if running.changes == 0 {
		return nil
	}
	return running.idle
}

// BeginMutation is the point after which a change to a repository runs to its
// end. The caller holds the lease and has made every check that can still
// refuse. A request that ended before this changes nothing. The effect outlives
// the request, so nothing after this uses the request's context: a change
// stopped halfway leaves states Git cannot take back. The engine waits for it
// before it ends.
//
// Defer finish; it records the change in the history.
func BeginMutation(ctx context.Context, dir string, paths []string) (effect Effect, finish func(), err error) {
	// Counted before the check: an engine that ends its requests and then sees
	// no change running can rely on none beginning.
	changeBegan()
	defer func() {
		if err != nil {
			changeEnded()
		}
	}()
	if err := ctx.Err(); err != nil {
		return Effect{}, nil, err
	}
	effect = Effect{context.WithValue(context.WithoutCancel(ctx), changingKey{}, true)}
	observer, ok := ctx.Value(mutationObserverKey{}).(MutationObserver)
	if !ok {
		return effect, changeEnded, nil
	}
	record, err := observer(ctx, dir, paths)
	if err != nil {
		return Effect{}, nil, err
	}
	return effect, func() {
		defer changeEnded()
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
