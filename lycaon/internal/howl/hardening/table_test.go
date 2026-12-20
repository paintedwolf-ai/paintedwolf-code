package hardening

import (
	"context"
	"testing"
)

func TestHardeningPolicyAndRegistration(t *testing.T) {
	spec := Policy()
	if len(spec.Limits) != 15 || len(Limits()) != 15 {
		t.Fatalf("got %d limits, want 15", len(spec.Limits))
	}
	if len(spec.Items) == 0 || len(spec.ApprovedFunctions) == 0 || len(spec.DDLFunctions) == 0 || len(spec.ApprovedModules) == 0 {
		t.Fatal("hardening spec lists must be non-empty")
	}
	if !FunctionAllowed("count", false) || FunctionAllowed("readfile", false) {
		t.Fatal("unexpected ordinary function decision")
	}
	if FunctionAllowed("sqlite_rename_table", false) || !FunctionAllowed("sqlite_rename_table", true) {
		t.Fatal("unexpected DDL-only function decision")
	}
	if !ValidRouteID(RouteSQLite3) || ValidRouteID(RouteID("bogus")) {
		t.Fatal("unexpected route ID validation")
	}
	// Exercise RegisterRoute and registeredRoutes in a clean snapshot.
	RegisterRoute(Route{
		ID: RouteWait,
		Open: func(context.Context) (*LiveConnection, error) {
			return nil, nil
		},
	})
	t.Cleanup(func() {
		registryMu.Lock()
		delete(registryRoutes, RouteWait)
		registryMu.Unlock()
	})
	if len(Policy().Routes) == 0 {
		t.Fatal("registered route not reflected in Policy().Routes")
	}
}
