// Package optionalwork runs work that a call can do without.
package optionalwork

import (
	"context"

	"github.com/lycaon/lycaon/internal/observability"
)

// Do runs work for a caller that leaves when ctx ends. The work may still be
// running then, so it must use only values that nobody changes or releases. It
// reports false when the caller left first or the work panicked; a panic is
// logged under component, because the work cannot fail the call it serves.
func Do[T any](ctx context.Context, component string, work func() T) (T, bool) {
	var none T
	if ctx.Err() != nil {
		return none, false
	}
	ended := make(chan T, 1)
	go func() {
		defer close(ended)
		defer func() {
			if recovered := recover(); recovered != nil {
				observability.LogRecoveredPanic(component, recovered)
			}
		}()
		ended <- work()
	}()
	select {
	case <-ctx.Done():
		return none, false
	case result, ok := <-ended:
		if !ok || ctx.Err() != nil {
			return none, false
		}
		return result, true
	}
}
