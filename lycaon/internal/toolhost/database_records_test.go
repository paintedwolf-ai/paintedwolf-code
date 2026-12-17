package toolhost

import (
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// Every relation that requires a value stops with its own code, the value it
// lacked and the example its catalog entry builds.
func TestRecordsFilterRequiredFacts(t *testing.T) {
	seen := 0
	catalog, err := recordrelations.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range catalog.Names() {
		rel, _ := recordrelations.Lookup(string(name))
		for _, q := range rel.Requires {
			seen++
			cause := DatabaseStop(shell.RecordsFilterRequired, &shell.StatementError{Index: 2, Err: &recordrelations.FilterRequiredError{Relation: rel.Name, Column: q.Column}}, shell.Result{})
			if cause.Code != "COMMAND_RECORDS_FILTER_REQUIRED" || cause.Data["database_relation"] != string(rel.Name) ||
				cause.Data["records_required"] != q.Column || cause.Data["records_example"] != rel.Example() || cause.Data["database_statement"] != int64(2) {
				t.Errorf("%s.%s: %s %v", rel.Name, q.Column, cause.Code, cause.Data)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no relation requires a value")
	}
}
