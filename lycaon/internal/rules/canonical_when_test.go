package rules

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vocabulary"
)

// Every unparameterized predicate reads a true value as itself and a false
// value as its negation.
func TestCanonicalWhenLeavesNegateEveryFalsePredicate(t *testing.T) {
	selected := 0
	for _, entry := range vocabulary.ExportCatalog() {
		if entry.Kind != "predicate" || entry.Parameterized {
			continue
		}
		selected++
		for _, invalid := range []any{nil, 0, "false"} {
			if leaves, err := CanonicalWhenLeaves(map[string]any{entry.ID: invalid}); err == nil || len(leaves) != 0 {
				t.Errorf("%s accepted non-boolean %v", entry.ID, invalid)
			}
		}
		for _, value := range []bool{true, false} {
			leaves, err := CanonicalWhenLeaves(map[string]any{entry.ID: value})
			testutil.FailErr(t, entry.ID, err)
			if len(leaves) != 1 || leaves[0].Name != entry.ID || leaves[0].Negated == value {
				t.Errorf("%s: %v -> %v, want one leaf negated=%v", entry.ID, value, leaves, !value)
			}
		}
	}
	if selected == 0 {
		t.Fatal("no unparameterized predicates selected")
	}
}
