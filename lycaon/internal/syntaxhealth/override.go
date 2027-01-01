package syntaxhealth

import (
	"context"
	"sync"
)

type overrideKey struct{}

// override is one call's reason to accept source that the check refuses, and
// the files it was needed for.
type override struct {
	reason string
	mu     sync.Mutex
	files  map[string]struct{}
}

// WithOverride accepts source that the check refuses, for this call. An empty
// reason restores the check.
func WithOverride(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, overrideKey{}, &override{reason: reason, files: map[string]struct{}{}})
}

func overrideFrom(ctx context.Context) *override {
	o, _ := ctx.Value(overrideKey{}).(*override)
	return o
}

// Overridden returns the call's reason and those of the files that the check
// refused under it.
func Overridden(ctx context.Context, files ...string) (string, []string) {
	o := overrideFrom(ctx)
	if o == nil {
		return "", nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	var needed []string
	for _, file := range files {
		if _, ok := o.files[file]; ok {
			needed = append(needed, file)
		}
	}
	return o.reason, needed
}

// settle applies the call's override to a refusal. A canceled call keeps it.
func settle(ctx context.Context, filename string, change Change) Change {
	o := overrideFrom(ctx)
	if change.Transition == TransitionAllowed || o == nil || o.reason == "" || ctx.Err() != nil {
		return change
	}
	o.mu.Lock()
	o.files[filename] = struct{}{}
	o.mu.Unlock()
	change.Transition, change.After.Status = TransitionAllowed, StatusOverridden
	return change
}
