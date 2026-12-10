package vocabulary

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
)

// Every leaf carrying properties is a declared predicate, and an evidence
// property names a declared gate type.
func TestLeafPropertiesNameDeclaredPredicates(t *testing.T) {
	for id, props := range leafProperties {
		if d, ok := declarations[id]; !ok || (d.Usage != Predicate && d.Usage != OverlayPredicate) {
			t.Fatalf("%s carries properties but is not a declared predicate", id)
		}
		if props.Evidence != "" && !slices.Contains(evidence.AllGateTypes(), props.Evidence) {
			t.Fatalf("%s: evidence %q is not a declared gate type", id, props.Evidence)
		}
		if props == (Properties{}) {
			t.Fatalf("%s declares no property", id)
		}
	}
	if _, ok := declarations[OrchestrationComplete]; !ok {
		t.Fatal("orchestration_complete is not declared")
	}
}
