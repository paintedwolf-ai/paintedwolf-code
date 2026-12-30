package toolhost

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestDatabaseStopRecordsNotAvailable(t *testing.T) {
	err := &shell.StatementError{
		Index: 2,
		Err: &recordrelations.NotAvailableError{
			Relation: recordrelations.Observations,
			Kind:     recordrelations.SessionKind,
			Scope:    "project",
			Reader:   "coordinator",
			Reason:   "scope_widening",
		},
	}
	stop := projectpaths.DatabaseStop(shell.RecordsNotAvailable, err, shell.Result{})
	if stop.Code != policycode.CommandRecordsNotAvailable {
		t.Fatalf("stop.Code = %q, want COMMAND_RECORDS_NOT_AVAILABLE", stop.Code)
	}
	if stop.Data["database_relation"] != "observations" ||
		stop.Data["records_kind"] != "session" ||
		stop.Data["records_reader"] != "coordinator" ||
		stop.Data["records_scope"] != "project" ||
		stop.Data["database_statement"] != int64(2) {
		t.Fatalf("unexpected stop.Data = %+v", stop.Data)
	}
	if got, _ := databaseGuestRefusal(err); got != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("databaseGuestRefusal = %q, want COMMAND_RECORDS_NOT_AVAILABLE", got)
	}
}

func TestDatabaseStopRecordsCopyRefused(t *testing.T) {
	cause := &shell.StatementError{
		Index: 2,
		Err: &shell.CopyRefusedError{
			Relations: []string{"messages", "observations"},
			Target:    "notes",
		},
	}
	stop := projectpaths.DatabaseStop(shell.RecordsCopyRefused, cause, shell.Result{Status: 1})
	if stop.Code != policycode.CommandRecordsCopyRefused {
		t.Fatalf("stop.Code = %q, want COMMAND_RECORDS_COPY_REFUSED", stop.Code)
	}
	gotRels, _ := stop.Data["records_read"].([]string)
	if !slices.Equal(gotRels, []string{"messages", "observations"}) {
		t.Fatalf("records_read = %v, want [messages observations]", stop.Data["records_read"])
	}
	if stop.Data["records_save_target"] != "notes" {
		t.Fatalf("records_save_target = %v, want notes", stop.Data["records_save_target"])
	}
	if got, _ := databaseGuestRefusal(cause); got != "COMMAND_RECORDS_COPY_REFUSED" {
		t.Fatalf("databaseGuestRefusal = %q, want COMMAND_RECORDS_COPY_REFUSED", got)
	}
}

func TestDatabaseStopNamesTheFiltersThatHelp(t *testing.T) {
	limit := func(filters ...string) error {
		return &recordrelations.WorkLimitError{Relation: "git_commit_files", NarrowBy: filters, Err: graph.ErrLimit}
	}
	stop := projectpaths.DatabaseStop(shell.BudgetExceeded, limit("sha", "path"), shell.Result{})
	filters, _ := stop.Data["database_limit_filters"].([]string)
	if stop.Data["database_limit"] != true || stop.Data["database_limit_relation"] != "git_commit_files" || !slices.Equal(filters, []string{"sha", "path"}) {
		t.Fatalf("limit facts %v", stop.Data)
	}
	if _, set := projectpaths.DatabaseStop(shell.BudgetExceeded, limit(), shell.Result{}).Data["database_limit_relation"]; set {
		t.Fatal("a read already filtered by every helpful column was told to filter")
	}
}
