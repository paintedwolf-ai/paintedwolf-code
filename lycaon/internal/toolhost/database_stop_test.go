package toolhost

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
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
	if got := databaseGuestRefusal(err); got != "COMMAND_RECORDS_NOT_AVAILABLE" {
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
	stop := DatabaseStop(shell.RecordsCopyRefused, cause, shell.Result{Status: 1})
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
	if got := databaseGuestRefusal(cause); got != "COMMAND_RECORDS_COPY_REFUSED" {
		t.Fatalf("databaseGuestRefusal = %q, want COMMAND_RECORDS_COPY_REFUSED", got)
	}
}

func TestDatabaseStopRecordRequestRefusals(t *testing.T) {
	hoErr := &recordrelations.HostOwnedError{Table: "plan", Column: "id"}
	if hoErr.Error() == "" {
		t.Fatal("empty HostOwnedError.Error()")
	}
	rej := DatabaseStop(shell.DatabaseHostOwned, hoErr, shell.Result{})
	if rej.Code != policycode.CommandDatabaseHostOwned {
		t.Fatalf("Code=%v, want COMMAND_DATABASE_HOST_OWNED", rej.Code)
	}
	if rej.Data["database_relation"] != "plan" || rej.Data["database_column"] != "id" {
		t.Fatalf("Data=%v, want database_relation=plan database_column=id", rej.Data)
	}

	invErr := &recordrelations.RequestInvalidError{Table: "plan_checks", Reason: "schema_protected", RowID: "r-1", Trigger: "bad_trig"}
	if invErr.Error() == "" || (&recordrelations.RequestInvalidError{Table: "plan", Reason: "too_many_rows", RowID: "p49"}).Error() == "" || (&recordrelations.RequestInvalidError{Table: "plan", Reason: "no_open_item"}).Error() == "" || (&recordrelations.RequestInvalidError{Reason: "name_reserved"}).Error() == "" {
		t.Fatal("empty RequestInvalidError.Error()")
	}
	rej2 := DatabaseStop(shell.PlanInvalid, invErr, shell.Result{})
	if rej2.Code != policycode.CommandPlanInvalid {
		t.Fatalf("Code=%v, want COMMAND_PLAN_INVALID", rej2.Code)
	}
	if rej2.Data["database_relation"] != "plan_checks" || rej2.Data["plan_reason"] != "schema_protected" || rej2.Data["plan_row_id"] != "r-1" || rej2.Data["database_trigger"] != "bad_trig" {
		t.Fatalf("Data=%v, want full plan refusal fields", rej2.Data)
	}

	rows := &recordrelations.RequestInvalidError{Table: string(recordrelations.Workers), Reason: "check_immutable"}
	accepts, _ := DatabaseStop(shell.PlanInvalid, rows, shell.Result{}).Data["database_accepts"].([]string)
	if want := []string{"`INSERT`", "`UPDATE (stop, stop_reason)`", "`UPDATE (results_ahead)`"}; !slices.Equal(accepts, want) {
		t.Fatalf("workers takes %v, want %v", accepts, want)
	}
}
