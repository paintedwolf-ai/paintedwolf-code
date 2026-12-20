package hardeningtest

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestExactActiveRouteCoverageAndStoreEnumeration(t *testing.T) {
	active := ActiveRouteIDs()
	if len(active) != 3 {
		t.Fatalf("got %d active routes (%v), want 3 (sqlite3, python, saved_view)", len(active), active)
	}
	noop := func(context.Context) (*LiveConnection, error) { return nil, nil }

	// Partial subset (missing python and saved_view) must fail exact active-route coverage.
	partial := NewRegistry()
	testutil.FailErr(t, "register sqlite3", partial.Register(Route{ID: hardening.RouteSQLite3, Open: noop}))
	if _, err := partial.RequireExactActive(active); err == nil {
		t.Fatal("missing active route must fail RequireExactActive")
	}

	// Registering all active routes succeeds; duplicate or unknown fails.
	testutil.FailErr(t, "register python", partial.Register(Route{ID: hardening.RoutePython, Open: noop}))
	testutil.FailErr(t, "register saved_view", partial.Register(Route{ID: hardening.RouteSavedView, Open: noop}))
	if err := partial.Register(Route{ID: hardening.RouteSavedView, Open: noop}); err == nil {
		t.Fatal("duplicate route registration must fail")
	}
	if err := partial.Register(Route{ID: hardening.RouteID("unknown"), Open: noop}); err == nil {
		t.Fatal("unknown route ID must fail")
	}
	routes, err := partial.RequireExactActive(active)
	testutil.FailErr(t, "require exact active routes", err)
	if len(routes) != 3 || routes[0].ID != hardening.RouteSQLite3 || routes[1].ID != hardening.RoutePython || routes[2].ID != hardening.RouteSavedView {
		t.Fatalf("unexpected active route order: %+v", routes)
	}

	// Enumerate the actual initialized internal store via sqlite_master.
	tables, err := InternalTablesFromStore(t.Context(), filepath.Join(t.TempDir(), "internal.db"))
	testutil.FailErr(t, "enumerate initialized internal store", err)
	if len(tables) < 100 {
		t.Fatalf("expected full initialized internal schema, got %d tables", len(tables))
	}
}
