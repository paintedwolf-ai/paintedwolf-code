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
	names := Names()
	if len(names) != len(kinds) || !slices.IsSorted(names) {
		t.Fatalf("Names() = %v", names)
	}
	for _, name := range names {
		k, ok := Lookup(" " + name + " ")
		if !ok || !k.Wait && !k.Watch {
			t.Fatalf("%s: lookup %v, wait %v, watch %v", name, ok, k.Wait, k.Watch)
		}
		if slices.Contains(WaitKinds(), name) != k.Wait || slices.Contains(WatchKinds(), name) != k.Watch {
			t.Errorf("%s: wait/watch lists disagree with the table", name)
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
