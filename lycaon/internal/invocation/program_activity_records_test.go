package invocation

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func statement(relations ...string) api.CommandDatabaseStatement {
	return api.CommandDatabaseStatement{Index: 1, Relations: relations, Rows: 2}
}

// Only one complete statement states a number; a zero of an incomplete read
// is never a confirmed absence.
func TestRecordsFoundOnlyFromACompleteRead(t *testing.T) {
	empty := api.CommandDatabaseStatement{Index: 1, Relations: []string{"observations"}}
	if got := recordsFound([]api.CommandDatabaseStatement{empty}); got == nil || got.Count != 0 || got.Noun != "results" {
		t.Fatalf("complete empty read = %+v", got)
	}
	missing, cut, limited := empty, empty, empty
	limited.Limited = true
	missing.Missing = []api.CommandRelationGap{{Relation: "observations", Reason: "shallow_history"}}
	cut.OutputCut = true
	for name, statements := range map[string][]api.CommandDatabaseStatement{"missing": {missing}, "cut": {cut}, "limited": {limited}, "two statements": {empty, empty}, "no total": {statement("scan_totals")}} {
		if got := recordsFound(statements); got != nil {
			t.Errorf("%s: stated %+v", name, got)
		}
	}
	totals := statement("scan_totals")
	totals.Totals = map[string]int64{"critical": 1, "high": 2, "medium": 3, "low": 4}
	if got, want := recordsFound([]api.CommandDatabaseStatement{totals}), (&api.ActionFact{Kind: api.ActionFactFound, Noun: "findings", Count: 10, High: 3, Medium: 3, Low: 4}); !reflect.DeepEqual(got, want) {
		t.Fatalf("totals = %+v, want %+v", got, want)
	}
}
