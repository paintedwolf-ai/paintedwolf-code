package gitstate

import "context"

// MutationPaths names the worktree files a Git effect may change.
type MutationPaths struct {
	// Known files are recorded only when the history already follows them, so a
	// branch switch does not take in the whole tree.
	Known []string
	// Exact lists each file the effect writes or removes; all are recorded.
	Exact []string
}

// MutationObserver brackets a live Git effect while its repository lease is held.
// Finishing records observations even when execution failed or was canceled.
type MutationObserver func(context.Context, string, MutationPaths) (func(context.Context) error, error)

type mutationObserverKey struct{}

func WithMutationObserver(ctx context.Context, observer MutationObserver) context.Context {
	return context.WithValue(ctx, mutationObserverKey{}, observer)
}

func BeginMutation(ctx context.Context, dir string, paths MutationPaths) (func(context.Context) error, error) {
	if observer, ok := ctx.Value(mutationObserverKey{}).(MutationObserver); ok {
		return observer(ctx, dir, paths)
	}
	return func(context.Context) error { return nil }, nil
}
