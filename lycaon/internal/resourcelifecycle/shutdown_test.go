package resourcelifecycle

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Each resource in turn uses up the release's time and does not end. Whatever
// does not use it still gets time and is released.
func TestShutdownHoldsBackOnlyWhatAnOpenResourceUses(t *testing.T) {
	order := []string{"work", "native", "cache", "store", "lock", "guard"}
	users := map[string][]string{"native": {"work"}, "cache": {"native"}, "lock": {"store"}, "guard": {AnyResource}}
	open := map[string][]string{
		"work": {"work", "native", "cache", "guard"}, "native": {"native", "cache", "guard"}, "cache": {"cache", "guard"},
		"store": {"store", "lock", "guard"}, "lock": {"lock", "guard"}, "guard": {"guard"},
	}
	for _, held := range order {
		t.Run(held, func(t *testing.T) {
			registry, scope := New(), DeviceScope()
			own, endOwn := context.WithCancel(t.Context())
			defer endOwn()
			for i, name := range order {
				testutil.FailErr(t, "track "+name, registry.Track(scope, name, i, func(ctx context.Context, _ Scope) error {
					if name == held {
						endOwn()
						<-ctx.Done()
					}
					return ctx.Err()
				}))
			}
			err := registry.Shutdown(own, scope, Shutdown{Users: users, Reserve: func() (context.Context, context.CancelFunc) {
				return context.WithCancel(t.Context())
			}})
			if err == nil {
				t.Error("the shutdown hid the open resource")
			}
			want := slices.Sorted(slices.Values(open[held]))
			if left := slices.Sorted(slices.Values(registry.Tracked(scope))); !slices.Equal(left, want) {
				t.Fatalf("left open %v, want %v", left, want)
			}
		})
	}
}

func TestShutdownReturnsWithoutAResourceThatIgnoresItsTime(t *testing.T) {
	registry, scope := New(), DeviceScope()
	own, endOwn := context.WithCancel(t.Context())
	never := make(chan struct{})
	defer close(never)
	var usedWhileOpen atomic.Bool
	testutil.FailErr(t, "track the stuck resource", registry.Track(scope, "stuck", 1, func(context.Context, Scope) error {
		endOwn()
		<-never
		return nil
	}))
	testutil.FailErr(t, "track what it uses", registry.Track(scope, "used", 2, func(context.Context, Scope) error {
		usedWhileOpen.Store(true)
		return nil
	}))
	err := registry.Shutdown(own, scope, Shutdown{
		Users: map[string][]string{"used": {"stuck"}},
		Reserve: func() (context.Context, context.CancelFunc) {
			spent, cancel := context.WithCancel(t.Context())
			cancel()
			return spent, cancel
		},
	})
	if err == nil || usedWhileOpen.Load() {
		t.Fatalf("shutdown = %v, closed what the stuck resource uses: %t", err, usedWhileOpen.Load())
	}
}
