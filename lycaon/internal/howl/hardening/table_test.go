package hardening

import "testing"

func TestHardeningPolicyAndRouteCatalog(t *testing.T) {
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
	active := 0
	for _, r := range spec.Routes {
		if r.Active {
			active++
		} else if r.Dependency == "" {
			t.Fatalf("deferred route %q missing dependency", r.ID)
		}
	}
	if len(spec.Routes) != 5 || active != 3 {
		t.Fatalf("got %d routes (%d active), want 5 (3 active)", len(spec.Routes), active)
	}
}
