package repochange

import (
	"context"
	"runtime"
	"testing"
	"weak"
)

type openerScope struct{ _ [64]byte }

type openerKey struct{}

// A root watch outlives the caller that opened it, so it must not keep that
// caller's context, or anything the context carries, reachable.
func TestRootWatchReleasesItsOpenersContext(t *testing.T) {
	root := t.TempDir()
	registry := newWatcherRegistry()
	t.Cleanup(registry.CloseAll)

	opener := weak.Make(open(t, registry, root))
	if !registry.Coverage(root).Watching {
		t.Fatal("root watch did not open")
	}
	for range 3 {
		runtime.GC()
	}
	if opener.Value() != nil {
		t.Fatal("open root watch keeps its opener's context reachable")
	}
}

func open(t *testing.T, registry *watcherRegistry, root string) *openerScope {
	scope := &openerScope{}
	registry.Ensure(context.WithValue(t.Context(), openerKey{}, scope), root)
	return scope
}
