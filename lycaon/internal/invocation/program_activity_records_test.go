package invocation

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

func statement(relations ...string) api.CommandDatabaseStatement {
	return api.CommandDatabaseStatement{Index: 1, Relations: relations, Rows: 2}
}

// Every relation reads as its catalog card or as a command, and a statement
// that is more than a read of records is always a command.
func TestRecordReaderIsTheRelationsOwn(t *testing.T) {
	for _, rel := range recordrelations.All() {
		plain := statement(string(rel.Name))
		if got := recordReader([]api.CommandDatabaseStatement{plain}); got != rel.Presentation.Tool {
			t.Errorf("%s: reader = %q, want %q", rel.Name, got, rel.Presentation.Tool)
		}
		if rel.Presentation.Tool == "" {
			continue
		}
		if rule := recordRule(rel.Presentation.Tool); rule.label != toolpresentation.Label(rel.Presentation.Tool) || rule.group == "" {
			t.Errorf("%s: rule = %+v", rel.Name, rule)
		}
		mixed, reshaped, uncredited := plain, plain, plain
		mixed.OtherTables, reshaped.Reshaped = true, true
		uncredited.Uncredited = []api.CommandRelationGap{{Relation: string(rel.Name), Reason: "not_identified"}}
		for name, stmt := range map[string]api.CommandDatabaseStatement{"mixed": mixed, "reshaped": reshaped, "uncredited": uncredited, "no relation": {Index: 2, Rows: 1}} {
			if got := recordReader([]api.CommandDatabaseStatement{plain, stmt}); got != "" {
				t.Errorf("%s: a %s statement reads as %q", rel.Name, name, got)
			}
		}
	}
	if got := recordReader([]api.CommandDatabaseStatement{statement("messages", "source_changes")}); got != "" {
		t.Errorf("two cards in one read = %q", got)
	}
	if got := recordReader([]api.CommandDatabaseStatement{statement("messages"), statement("observations")}); got != "recall" {
		t.Errorf("two reads with one card = %q", got)
	}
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
