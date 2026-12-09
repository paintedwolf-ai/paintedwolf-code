package reviewcoverage

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// A gap leaves an assignment's scope exactly where its declared gate applies.
func TestEveryGatedFactKindLeavesTheScopeWhereItsGateApplies(t *testing.T) {
	kinds := []string{"undeclared"}
	for kind := range factGates {
		kinds = append(kinds, kind)
	}
	for _, kind := range kinds {
		for _, phase := range []string{"review", "other"} {
			gap := Fact{ID: kind + "/" + phase, Kind: kind, Subject: "s", Phase: "review"}
			assignment := Assign(Facts{Gaps: []Fact{gap}}, api.CoverageReview{}, phase)
			kept := len(assignment.Facts.Gaps) == 1
			var want bool
			switch factGates[kind] {
			case gateEveryPhase:
				want = false
			case gateOwnPhase:
				want = phase != "review"
			default:
				want = true
			}
			if kept != want {
				t.Errorf("%s in phase %s kept = %v, want %v", kind, phase, kept, want)
			}
		}
	}
}
