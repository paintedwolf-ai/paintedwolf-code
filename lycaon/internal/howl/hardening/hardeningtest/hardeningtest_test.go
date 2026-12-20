package hardeningtest

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestExactActiveRouteCoverageAndStoreEnumeration(t *testing.T) {
	active := ActiveRouteIDs()
	wantActive := []hardening.RouteID{hardening.RouteSQLite3, hardening.RoutePython, hardening.RouteSavedView}
	if !slices.Equal(active, wantActive) {
		t.Fatalf("active routes = %v, want %v", active, wantActive)
	}
	noop := func(context.Context) (*LiveConnection, error) { return nil, nil }

	// Partial subset (missing python and saved_view) must fail exact active-route coverage.
	partial := NewRegistry()
	testutil.FailErr(t, "register sqlite3", partial.Register(Route{ID: hardening.RouteSQLite3, Open: noop}))
	if _, err := partial.RequireExactActive(active); err == nil {
		t.Fatal("missing active route must fail RequireExactActive")
	}

	// Same-count substitution (wait in place of python) must also fail.
	substituted := NewRegistry()
	testutil.FailErr(t, "register sqlite3", substituted.Register(Route{ID: hardening.RouteSQLite3, Open: noop}))
	testutil.FailErr(t, "register saved_view", substituted.Register(Route{ID: hardening.RouteSavedView, Open: noop}))
	testutil.FailErr(t, "register wait", substituted.Register(Route{ID: hardening.RouteWait, Open: noop}))
	if _, err := substituted.RequireExactActive(active); err == nil {
		t.Fatal("same-count route substitution must fail RequireExactActive")
	}

	// Registering the exact active set succeeds; duplicate or unknown fails.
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
	gotIDs := make([]hardening.RouteID, len(routes))
	for i, r := range routes {
		gotIDs[i] = r.ID
	}
	if !slices.Equal(gotIDs, wantActive) {
		t.Fatalf("resolved active routes = %v, want %v", gotIDs, wantActive)
	}

	// Enumerate the actual initialized internal store via sqlite_master.
	tables, err := InternalTablesFromStore(t.Context(), filepath.Join(t.TempDir(), "internal.db"))
	testutil.FailErr(t, "enumerate initialized internal store", err)
	for _, wantTable := range []string{"people", "projects", "project_roots"} {
		if !slices.Contains(tables, wantTable) {
			t.Fatalf("initialized internal store missing expected table %q", wantTable)
		}
	}
}
