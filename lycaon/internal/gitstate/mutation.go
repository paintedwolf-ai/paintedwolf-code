package gitstate

import (
	"context"
	"log/slog"
	"time"
)

// MutationPaths names the worktree files a Git effect may change.
type MutationPaths struct {
	// Known files are recorded only when the history already follows them, so a
	// branch switch does not take in the whole tree.
	Known []string
	// Exact lists each file the effect writes or removes; all are recorded.
	Exact []string
}

// MutationObserver brackets a live Git effect while its repository lease is held.
// Finishing records observations even when the effect failed.
type MutationObserver func(context.Context, string, MutationPaths) (func(context.Context) error, error)

type (
	mutationObserverKey struct{}
	contentKeeperKey    struct{}
	unrecordedKey       struct{}
)

// ContentKeeper reports whether the history stores the content of the file at
// path, relative to dir, when a Git effect names it.
type ContentKeeper func(ctx context.Context, dir, path string) (bool, error)

func WithContentKeeper(ctx context.Context, keeper ContentKeeper) context.Context {
	return context.WithValue(ctx, contentKeeperKey{}, keeper)
}

// KeepsContent asks the keeper in ctx. Without one, nothing is kept.
func KeepsContent(ctx context.Context, dir, path string) (bool, error) {
	keeper, ok := ctx.Value(contentKeeperKey{}).(ContentKeeper)
	if !ok {
		return false, nil
	}
	return keeper(ctx, dir, path)
}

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
type Effect struct {
	ctx context.Context
}

func (e Effect) Deadline() (time.Time, bool) { return e.ctx.Deadline() }
func (e Effect) Done() <-chan struct{}       { return e.ctx.Done() }
func (e Effect) Err() error                  { return e.ctx.Err() }
func (e Effect) Value(key any) any           { return e.ctx.Value(key) }

// Rehearse permits changes to a private copy or index, which nobody misses when
// the request ends halfway.
func Rehearse(ctx context.Context) Effect { return Effect{ctx} }

// BeginMutation is the point after which a change to a repository runs to its
// end. The caller holds the lease and has made every check that can still
// refuse. A request that ended before this changes nothing. The effect outlives
// the request, so nothing after this uses the request's context: a change
// stopped halfway leaves states Git cannot take back. Each Git command keeps
// its own time limit.
//
// Defer finish; it records the change in the history.
func BeginMutation(ctx context.Context, dir string, paths MutationPaths) (effect Effect, finish func(), err error) {
	if err := ctx.Err(); err != nil {
		return Effect{}, nil, err
	}
	effect = Effect{context.WithoutCancel(ctx)}
	observer, ok := ctx.Value(mutationObserverKey{}).(MutationObserver)
	if !ok {
		return effect, func() {}, nil
	}
	record, err := observer(ctx, dir, paths)
	if err != nil {
		return Effect{}, nil, err
	}
	return effect, func() {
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
