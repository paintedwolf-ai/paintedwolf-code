package toolhost

import (
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	stop := DatabaseStop(shell.RecordsNotAvailable, err, shell.Result{})
	if stop.Code != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("stop.Code = %q, want COMMAND_RECORDS_NOT_AVAILABLE", stop.Code)
	}
	if stop.Data["database_relation"] != "observations" ||
		stop.Data["records_kind"] != "session" ||
		stop.Data["records_reader"] != "coordinator" ||
		stop.Data["records_scope"] != "project" ||
		stop.Data["database_statement"] != int64(2) {
		t.Fatalf("unexpected stop.Data = %+v", stop.Data)
	}
	if got := databaseGuestRefusal(err); got != "COMMAND_RECORDS_NOT_AVAILABLE" {
		t.Fatalf("databaseGuestRefusal = %q, want COMMAND_RECORDS_NOT_AVAILABLE", got)
	}
}
