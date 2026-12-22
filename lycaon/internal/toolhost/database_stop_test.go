package toolhost

import (
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
)

func TestDatabaseStopRecordRequestRefusals(t *testing.T) {
	hoErr := &shell.HostOwnedRefusal{Table: "plan", Column: "id"}
	if hoErr.Error() == "" {
		t.Fatal("empty HostOwnedRefusal.Error()")
	}
	rej := DatabaseStop(shell.DatabaseHostOwned, hoErr, shell.Result{})
	if rej.Code != "COMMAND_DATABASE_HOST_OWNED" {
		t.Fatalf("Code=%q, want COMMAND_DATABASE_HOST_OWNED", rej.Code)
	}
	if rej.Data["database_relation"] != "plan" || rej.Data["database_column"] != "id" {
		t.Fatalf("Data=%v, want database_relation=plan database_column=id", rej.Data)
	}

	invErr := &shell.RequestInvalidRefusal{Table: "plan_checks", Reason: "schema_protected", RowID: "r-1", Trigger: "bad_trig"}
	if invErr.Error() == "" || (&shell.RequestInvalidRefusal{Table: "plan", Reason: "too_many_rows", RowID: "p49"}).Error() == "" || (&shell.RequestInvalidRefusal{Table: "plan", Reason: "no_open_item"}).Error() == "" || (&shell.RequestInvalidRefusal{Reason: "name_reserved"}).Error() == "" {
		t.Fatal("empty RequestInvalidRefusal.Error()")
	}
	rej2 := DatabaseStop(shell.PlanInvalid, invErr, shell.Result{})
	if rej2.Code != "COMMAND_PLAN_INVALID" {
		t.Fatalf("Code=%q, want COMMAND_PLAN_INVALID", rej2.Code)
	}
	if rej2.Data["database_relation"] != "plan_checks" || rej2.Data["plan_reason"] != "schema_protected" || rej2.Data["plan_row_id"] != "r-1" || rej2.Data["database_trigger"] != "bad_trig" {
		t.Fatalf("Data=%v, want full plan refusal fields", rej2.Data)
	}
}
