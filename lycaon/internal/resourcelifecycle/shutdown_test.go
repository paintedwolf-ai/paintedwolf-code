package resourcelifecycle

import (
	"context"
	"errors"
	"slices"
	"strings"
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
						return context.Canceled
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

// The release's time ends while a resource closes. The resource goes on in the
// reserve, and what it uses closes after it.
func TestShutdownFinishesWhatItsTimeCutShort(t *testing.T) {
	registry, scope := New(), DeviceScope()
	own, endOwn := context.WithCancel(t.Context())
	defer endOwn()
	var closed []string
	testutil.FailErr(t, "track the late resource", registry.Track(scope, "late", 1, func(ctx context.Context, _ Scope) error {
		if own.Err() == nil {
			endOwn()
			<-ctx.Done()
		}
		if ctx.Err() == nil {
			closed = append(closed, "late")
		}
		return ctx.Err()
	}))
	testutil.FailErr(t, "track what it uses", registry.Track(scope, "used", 2, func(context.Context, Scope) error {
		closed = append(closed, "used")
		return nil
	}))
	testutil.FailErr(t, "shut down", registry.Shutdown(own, scope, Shutdown{
		Users: map[string][]string{"used": {"late"}},
		Reserve: func() (context.Context, context.CancelFunc) {
			return context.WithCancel(t.Context())
		},
	}))
	if want := []string{"late", "used"}; !slices.Equal(closed, want) || len(registry.Tracked(scope)) != 0 {
		t.Fatalf("closed %v, want %v; left open %v", closed, want, registry.Tracked(scope))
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
	testutil.FailErr(t, "track a resource that ends with a fault", registry.Track(scope, "faulty", 0, func(context.Context, Scope) error {
		return errors.New("the file is gone")
	}))
	err := registry.Shutdown(own, scope, Shutdown{
		Users: map[string][]string{"used": {"stuck"}},
		Reserve: func() (context.Context, context.CancelFunc) {
			spent, cancel := context.WithCancel(t.Context())
			cancel()
			return spent, cancel
		},
	})
	if usedWhileOpen.Load() {
		t.Error("the shutdown closed what the stuck resource uses")
	}
	if !errors.Is(err, errStillRunning) || !strings.HasPrefix(err.Error(), "stuck: ") {
		t.Errorf("shutdown = %v, want the resource that still runs named first", err)
	}
}
