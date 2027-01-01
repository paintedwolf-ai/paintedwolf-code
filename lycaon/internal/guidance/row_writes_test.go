package guidance

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// What the parts of a call wrote adds up, and a part that is reported twice
// counts once. What matched nothing is said beside what did.
func TestRowWritesAddUpAcrossThePartsOfACall(t *testing.T) {
	first := RowWrites{Relation: recordrelations.Plan, Write: "a/1/commit", Changed: 1}
	second := RowWrites{Relation: recordrelations.Plan, Write: "b/1/commit", Changed: 2, Same: 1}
	missed := RowWrites{Relation: recordrelations.Plan, Write: "b/3", Unmatched: recordrelations.WriteFormUpdate}
	facts := ToolResultFacts{}.WithRowWrites(first, missed)
	facts = facts.Merge(ToolResultFacts{}.WithRowWrites(first, second, missed))
	got := RenderRowWrites(facts.RowWrites)
	plan, _ := recordrelations.Lookup(string(recordrelations.Plan))
	want := []string{recordrelations.RowsChanged(recordrelations.Plan, 3, 1), recordrelations.Unmatched(plan, recordrelations.WriteFormUpdate)}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("lines = %q, want %q", got, want)
	}
}
