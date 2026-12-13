package contributionkind

import "testing"

func TestAllKindsRoundTripUnitRoots(t *testing.T) {
	t.Parallel()

	kinds := All()
	if len(kinds) == 0 {
		t.Fatal("All() returned no contribution kinds")
	}
	seen := map[string]bool{}
	for _, k := range kinds {
		if seen[k] {
			t.Fatalf("duplicate kind %q", k)
		}
		seen[k] = true
		root := UnitRoot(k)
		got, ok := ForUnitRoot(root)
		if !ok || got != k {
			t.Fatalf("ForUnitRoot(%q) = (%q, %t), want (%q, true)", root, got, ok, k)
		}
	}
	if _, ok := ForUnitRoot("not-a-contribution"); ok {
		t.Fatal("ForUnitRoot accepted root without contributions/ prefix")
	}
	if _, ok := ForUnitRoot(RootPrefix + "unknown"); ok {
		t.Fatal("ForUnitRoot accepted unknown contribution kind")
	}
	kinds[0] = "mutated"
	if All()[0] != Command {
		t.Fatal("All() did not return a defensive copy")
	}
}
