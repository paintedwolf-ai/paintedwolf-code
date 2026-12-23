package evidence

import (
	"slices"
	"testing"
)

// Every gate type's requirement is answered by a declared gate type that
// answers its own requirement.
func TestRequirementGateTypesAreDeclaredFixedPoints(t *testing.T) {
	all := AllGateTypes()
	for _, gate := range all {
		answer := RequirementGateType(gate)
		if !slices.Contains(all, answer) || RequirementGateType(answer) != answer {
			t.Fatalf("%s answered by %s", gate, answer)
		}
	}
	for gate, answer := range requirementGateTypes {
		if !slices.Contains(all, gate) || gate == answer {
			t.Fatalf("requirement declaration %s → %s", gate, answer)
		}
	}
}
