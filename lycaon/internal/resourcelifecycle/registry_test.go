package resourcelifecycle

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRegistryReleaseAndDispose(t *testing.T) {
	registry := New()
	scope := SessionScope("s1")
	var calls []string
	failKind := true
	if err := registry.Register(ScopeSession, "kind", 20, func(context.Context, Scope) error {
		calls = append(calls, "kind")
		if failKind {
			return errors.New("kind failed")
		}
		return nil
	}); err != nil {
		testutil.FailErr(t, "register kind cleanup", err)
	}
	if err := registry.Track(scope, "tracked", 10, func(context.Context, Scope) error {
		calls = append(calls, "tracked")
		return nil
	}); err != nil {
		testutil.FailErr(t, "track resource", err)
	}
	if err := registry.Release(t.Context(), scope); err == nil {
		t.Fatal("release should join cleanup failures")
	}
	if !reflect.DeepEqual(calls, []string{"tracked", "kind"}) {
		t.Fatalf("calls = %v", calls)
	}
	failKind = false
	calls = nil
	_ = registry.Dispose(t.Context(), scope)
	_ = registry.Dispose(t.Context(), scope)
	if !reflect.DeepEqual(calls, []string{"kind"}) {
		t.Fatalf("terminal calls = %v", calls)
	}
	if err := registry.Track(scope, "late", 1, func(context.Context, Scope) error { return nil }); err == nil {
		t.Fatal("disposed scope accepted a resource")
	}
}

func TestRegistrySerializesOneScope(t *testing.T) {
	registry := New()
	scope := SessionScope("s1")
	started := make(chan struct{}, 1)
	resume := make(chan struct{})
	var mu sync.Mutex
	active := 0
	maxActive := 0
	testutil.FailErr(t, "register cleanup", registry.Register(ScopeSession, "session", 1, func(context.Context, Scope) error {
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		mu.Unlock()
		started <- struct{}{}
		<-resume
		mu.Lock()
		active--
		mu.Unlock()
		return nil
	}))
	done := make(chan error, 2)
	go func() { done <- registry.Release(t.Context(), scope) }()
	<-started
	go func() { done <- registry.Release(t.Context(), scope) }()
	close(resume)
	testutil.FailErr(t, "first release", <-done)
	testutil.FailErr(t, "second release", <-done)
	if maxActive != 1 {
		t.Fatalf("max active cleanup = %d", maxActive)
	}
}

func TestRegistryRetriesFailedTrackedCleanup(t *testing.T) {
	registry := New()
	scope := SessionScope("s1")
	attempts := 0
	testutil.FailErr(t, "track resource", registry.Track(scope, "resource", 1, func(context.Context, Scope) error {
		attempts++
		if attempts == 1 {
			return errors.New("close failed")
		}
		return nil
	}))
	if err := registry.Dispose(t.Context(), scope); err == nil {
		t.Fatal("dispose succeeded on failed cleanup")
	}
	testutil.FailErr(t, "retry dispose", registry.Dispose(t.Context(), scope))
	if attempts != 2 {
		t.Fatalf("cleanup attempts = %d", attempts)
	}
	if err := registry.Track(scope, "late", 1, func(context.Context, Scope) error { return nil }); err == nil {
		t.Fatal("disposed scope accepted a resource")
	}
}

func TestRegistryForgetsTerminalScopeState(t *testing.T) {
	registry := New()
	scope := SessionScope("deleted")
	testutil.FailErr(t, "dispose", registry.Dispose(t.Context(), scope))
	if len(registry.scopes) != 1 {
		t.Fatalf("retained scopes = %d, want terminal tombstone", len(registry.scopes))
	}
	testutil.FailErr(t, "forget disposed", registry.ForgetDisposed(scope))
	if len(registry.scopes) != 0 {
		t.Fatalf("retained scopes = %d after durable deletion", len(registry.scopes))
	}
}

func TestDisposalRulesRunOnlyWhenTheScopeIsDisposed(t *testing.T) {
	registry := New()
	scope := SessionScope("s1")
	var calls []string
	testutil.FailErr(t, "register release rule", registry.Register(ScopeSession, "run", 10, func(context.Context, Scope) error {
		calls = append(calls, "run")
		return nil
	}))
	testutil.FailErr(t, "register disposal rule", registry.RegisterDisposal(ScopeSession, "lifetime", 20, func(context.Context, Scope) error {
		calls = append(calls, "lifetime")
		return nil
	}))
	testutil.FailErr(t, "release", registry.Release(context.Background(), scope))
	if !reflect.DeepEqual(calls, []string{"run"}) {
		t.Fatalf("release ran %v, want only the release rule", calls)
	}
	calls = nil
	testutil.FailErr(t, "dispose", registry.Dispose(context.Background(), scope))
	if !reflect.DeepEqual(calls, []string{"run", "lifetime"}) {
		t.Fatalf("dispose ran %v, want both rules in order", calls)
	}
}

func TestCanceledCleanupPreservesTrackedResourcesAndRegisteredRulesForRetry(t *testing.T) {
	for _, stopError := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(stopError.Error(), func(t *testing.T) {
			registry, scope := New(), DeviceScope()
			var calls []string
			first := true
			testutil.FailErr(t, "track earlier cleanup", registry.Track(scope, "earlier", 10, func(context.Context, Scope) error {
				calls = append(calls, "earlier")
				return nil
			}))
			testutil.FailErr(t, "register ordered drain", registry.RegisterDisposal(ScopeDevice, "drain", 20, func(context.Context, Scope) error {
				calls = append(calls, "drain")
				if first {
					first = false
					return fmt.Errorf("drain interrupted: %w", stopError)
				}
				return nil
			}))
			testutil.FailErr(t, "track deferred cleanup", registry.Track(scope, "deferred", 30, func(context.Context, Scope) error {
				calls = append(calls, "deferred")
				return nil
			}))
			testutil.FailErr(t, "register final cleanup", registry.RegisterDisposal(ScopeDevice, "final", 40, func(context.Context, Scope) error {
				calls = append(calls, "final")
				return nil
			}))
			if err := registry.Dispose(t.Context(), scope); !errors.Is(err, stopError) {
				t.Fatalf("interrupted disposal=%v", err)
			}
			if !reflect.DeepEqual(calls, []string{"earlier", "drain"}) {
				t.Fatalf("cleanup crossed interrupted drain: %v", calls)
			}
			testutil.FailErr(t, "retry disposal", registry.Dispose(t.Context(), scope))
			if !reflect.DeepEqual(calls, []string{"earlier", "drain", "drain", "deferred", "final"}) {
				t.Fatalf("retry lost or repeated tracked cleanup: %v", calls)
			}
		})
	}
}

func TestRegistryTrackedListsReleaseOrder(t *testing.T) {
	registry := New()
	scope := DeviceScope()
	var released []string
	for _, tc := range []struct {
		name  string
		order int
	}{{"storage", 30}, {"admission", 10}, {"b-service", 20}, {"a-service", 20}} {
		name := tc.name
		testutil.FailErr(t, "track "+name, registry.Track(scope, name, tc.order, func(context.Context, Scope) error {
			released = append(released, name)
			return nil
		}))
	}
	want := []string{"admission", "a-service", "b-service", "storage"}
	if got := registry.Tracked(scope); !reflect.DeepEqual(got, want) {
		t.Fatalf("Tracked = %v, want %v", got, want)
	}
	testutil.FailErr(t, "dispose", registry.Dispose(t.Context(), scope))
	if !reflect.DeepEqual(released, want) {
		t.Fatalf("released = %v, want %v", released, want)
	}
	if got := registry.Tracked(scope); len(got) != 0 {
		t.Fatalf("Tracked after dispose = %v, want none", got)
	}
	if got := registry.Tracked(SessionScope("unknown")); len(got) != 0 {
		t.Fatalf("Tracked on an unknown scope = %v, want none", got)
	}
}

// Whatever orders resources declare, each releases before every resource it
// depends on, resources without that relation keep their order, and Tracked
// matches the release.
func TestRegistryReleasesDependentsBeforeTheirDependency(t *testing.T) {
	orders := []int{10, 20, 30}
	for _, watchers := range orders {
		for _, producer := range orders {
			for _, other := range orders {
				t.Run(fmt.Sprintf("watchers=%d/producer=%d/other=%d", watchers, producer, other), func(t *testing.T) {
					registry := New()
					scope := DeviceScope()
					var released []string
					track := func(name string, order int, dependsOn ...Dependency) {
						testutil.FailErr(t, "track "+name, registry.Track(scope, name, order, func(context.Context, Scope) error {
							released = append(released, name)
							return nil
						}, dependsOn...))
					}
					track("watchers", watchers)
					track("producer", producer, "watchers")
					track("catalog", other, "watchers")
					track("storage", 25)
					tracked := registry.Tracked(scope)
					if got := registry.DependentsOf(scope, "watchers"); !reflect.DeepEqual(got, []string{"catalog", "producer"}) {
						t.Fatalf("DependentsOf = %v, want catalog and producer", got)
					}
					testutil.FailErr(t, "dispose", registry.Dispose(t.Context(), scope))
					if !reflect.DeepEqual(released, tracked) {
						t.Fatalf("released %v, Tracked listed %v", released, tracked)
					}
					index := func(name string) int { return slices.Index(released, name) }
					for _, dependent := range []string{"producer", "catalog"} {
						if index(dependent) > index("watchers") {
							t.Fatalf("%s released after its dependency: %v", dependent, released)
						}
					}
					if (other < 25) != (index("catalog") < index("storage")) {
						t.Fatalf("catalog and storage lost their order: %v", released)
					}
				})
			}
		}
	}
}

// A dependency that leads back to the resource is refused with the cycle, and
// the refused resource is not tracked.
func TestRegistryRefusesDependencyCycles(t *testing.T) {
	for _, tc := range []struct {
		name      string
		existing  map[string][]Dependency
		resource  string
		dependsOn []Dependency
		want      []string
	}{
		{name: "self", resource: "a", dependsOn: []Dependency{"a"}, want: []string{"a", "a"}},
		{name: "pair", existing: map[string][]Dependency{"b": {"a"}}, resource: "a", dependsOn: []Dependency{"b"}, want: []string{"a", "b", "a"}},
		{name: "chain", existing: map[string][]Dependency{"b": {"c"}, "c": {"a"}}, resource: "a", dependsOn: []Dependency{"b"}, want: []string{"a", "b", "c", "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := New()
			scope := DeviceScope()
			noop := func(context.Context, Scope) error { return nil }
			for name, dependsOn := range tc.existing {
				testutil.FailErr(t, "track "+name, registry.Track(scope, name, 10, noop, dependsOn...))
			}
			err := registry.Track(scope, tc.resource, 10, noop, tc.dependsOn...)
			var cycle *DependencyCycleError
			if !errors.As(err, &cycle) || !reflect.DeepEqual(cycle.Resources, tc.want) {
				t.Fatalf("Track = %v, want the cycle %v", err, tc.want)
			}
			if slices.Contains(registry.Tracked(scope), tc.resource) {
				t.Fatalf("refused resource %s is tracked", tc.resource)
			}
		})
	}
}
