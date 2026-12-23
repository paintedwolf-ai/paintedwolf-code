package watchkind

import (
	"slices"
	"testing"
)

func TestAccessorsReadTheTable(t *testing.T) {
	predicates := map[string]struct {
		fn    func(Kind) bool
		field func(Kind) bool
	}{
		"standing":             {IsStanding, func(k Kind) bool { return k.Standing }},
		"source_backed":        {IsSourceBacked, func(k Kind) bool { return k.SourceBacked }},
		"scheduled":            {IsScheduled, func(k Kind) bool { return k.Scheduled }},
		"coordinator_snapshot": {NeedsCoordinatorSnapshot, func(k Kind) bool { return k.CoordinatorSnapshot }},
		"worker_decision":      {MatchesWorkerDecision, func(k Kind) bool { return k.WorkerDecision }},
	}
	if len(kinds) == 0 {
		t.Fatal("expected declared watch/wait condition kinds")
	}
	for name := range kinds {
		k, ok := Lookup(" " + name + " ")
		if !ok || !k.Wait && !k.Watch {
			t.Fatalf("%s: lookup %v, wait %v, watch %v", name, ok, k.Wait, k.Watch)
		}
		for _, arg := range append(slices.Clone(k.Arguments), "undeclared_argument") {
			if Accepts(name, arg) != slices.Contains(k.Arguments, arg) {
				t.Errorf("%s: Accepts(%s) disagrees with the table", name, arg)
			}
		}
		for label, p := range predicates {
			if Is(name, p.fn) != p.field(k) {
				t.Errorf("%s: %s disagrees with the table", name, label)
			}
		}
	}
	for label, p := range predicates {
		if Is("undeclared_kind", p.fn) {
			t.Errorf("undeclared kind is %s", label)
		}
	}
	if Accepts("undeclared_kind", "kind") {
		t.Error("an undeclared kind accepts an argument")
	}
}
