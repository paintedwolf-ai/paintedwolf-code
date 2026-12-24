package gitstate

import (
	"context"
	"errors"
	"fmt"
)

// MutationObserver brackets a live Git effect while its repository lease is held.
// Finishing records observations even when the effect failed.
type MutationObserver func(context.Context, string, []string) (func(context.Context) error, error)

type mutationObserverKey struct{}

func WithMutationObserver(ctx context.Context, observer MutationObserver) context.Context {
	return context.WithValue(ctx, mutationObserverKey{}, observer)
}

// BeginMutation is the point after which a change to a repository runs to its
// end. The caller holds the lease and has made every check that can still
// refuse. A request that ended before this changes nothing. The returned
// context outlives the request, so replace the request's context with it: a
// change stopped halfway leaves states Git cannot take back. Each Git command
// keeps its own time limit.
//
// Defer finish with the caller's error; it records the change in the history.
func BeginMutation(ctx context.Context, dir string, paths []string) (effect context.Context, finish func(*error), err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	effect = context.WithoutCancel(ctx)
	observer, ok := ctx.Value(mutationObserverKey{}).(MutationObserver)
	if !ok {
		return effect, func(*error) {}, nil
	}
	record, err := observer(ctx, dir, paths)
	if err != nil {
		return nil, nil, err
	}
	return effect, func(result *error) {
		if err := record(effect); err != nil {
			*result = errors.Join(*result, fmt.Errorf("record Git history: %w", err))
		}
	}, nil
}
