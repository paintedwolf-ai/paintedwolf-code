package hardening

import (
	"slices"
	"testing"
)

func TestHardeningPolicyAndRouteCatalog(t *testing.T) {
	spec := Policy()

	// Limits: unique IDs and non-empty names, equal to Limits(), with defensive copy semantics.
	seenLimitIDs := map[int]bool{}
	seenLimitNames := map[string]bool{}
	for _, row := range spec.Limits {
		if row.Name == "" || seenLimitIDs[row.ID] || seenLimitNames[row.Name] {
			t.Fatalf("invalid or duplicate limit row %+v", row)
		}
		seenLimitIDs[row.ID] = true
		seenLimitNames[row.Name] = true
	}
	if !slices.Equal(spec.Limits, Limits()) {
		t.Fatal("Limits() diverged from Policy().Limits")
	}
	spec.Limits[0].Value = -1
	if Limits()[0].Value == -1 {
		t.Fatal("mutating Policy().Limits mutated shared hardening state")
	}

	// Functional admission behavior: ordinary approved, DDL-only, and refused functions.
	if !FunctionAllowed("count", false) || !FunctionAllowed("COUNT", false) {
		t.Fatal("approved function count must be admitted case-insensitively")
	}
	if FunctionAllowed("readfile", false) || FunctionAllowed("readfile", true) {
		t.Fatal("refused function readfile must never be admitted")
	}
	if FunctionAllowed("sqlite_rename_table", false) || !FunctionAllowed("sqlite_rename_table", true) {
		t.Fatal("DDL-only function sqlite_rename_table must be admitted only under DDL")
	}

	// Authoritative route catalog: unique IDs, exact active and deferred sets,
	// and explicit dependencies on every deferred route.
	seenRoutes := map[RouteID]bool{}
	var gotActive, gotDeferred []RouteID
	for _, r := range spec.Routes {
		if r.ID == "" || seenRoutes[r.ID] {
			t.Fatalf("invalid or duplicate route %+v", r)
		}
		seenRoutes[r.ID] = true
		if r.Active {
			if r.Dependency != "" {
				t.Fatalf("active route %q unexpectedly declares dependency %q", r.ID, r.Dependency)
			}
			gotActive = append(gotActive, r.ID)
		} else {
			if r.Dependency == "" {
				t.Fatalf("deferred route %q missing dependency", r.ID)
			}
			gotDeferred = append(gotDeferred, r.ID)
		}
	}
	wantActive := []RouteID{RouteSQLite3, RouteSavedView}
	if !slices.Equal(gotActive, wantActive) {
		t.Fatalf("active route set = %v, want %v", gotActive, wantActive)
	}
	wantDeferred := []RouteID{RoutePython, RouteWait, RouteSubscribe}
	if !slices.Equal(gotDeferred, wantDeferred) {
		t.Fatalf("deferred route set = %v, want %v", gotDeferred, wantDeferred)
	}

	// Single-source-of-truth function signature classification.
	for _, tc := range []struct {
		name    string
		arity   int
		hasOver bool
		want    FunctionRole
	}{
		{"min", 1, false, FunctionAggregate},
		{"min", 2, false, FunctionScalar},
		{"max", 1, false, FunctionAggregate},
		{"max", 3, false, FunctionScalar},
		{"min", 2, true, FunctionWindow},
		{"min", 0, false, FunctionUnknown},
		{"count", 1, false, FunctionAggregate},
		{"count", 1, true, FunctionWindow},
		{"row_number", 0, true, FunctionWindow},
		{"coalesce", 2, false, FunctionScalar},
		{"readfile", 1, false, FunctionUnknown},
		{"unknown_custom_fn", 1, false, FunctionUnknown},
	} {
		if got := ClassifyApprovedFunction(tc.name, tc.arity, tc.hasOver); got != tc.want {
			t.Fatalf("ClassifyApprovedFunction(%q, %d, %v) = %v, want %v", tc.name, tc.arity, tc.hasOver, got, tc.want)
		}
	}
}
