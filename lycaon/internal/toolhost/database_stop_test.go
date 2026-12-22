package toolhost

import (
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/shell"
)

func TestDatabaseStopRecordRequestRefusals(t *testing.T) {
	hoErr := &admit.HostOwnedError{Table: "plan", Column: "id"}
	rej := DatabaseStop(shell.DatabaseHostOwned, hoErr, shell.Result{})
	if rej.Code != "COMMAND_DATABASE_HOST_OWNED" {
		t.Fatalf("Code=%q, want COMMAND_DATABASE_HOST_OWNED", rej.Code)
	}
	if rej.Data["database_relation"] != "plan" || rej.Data["database_column"] != "id" {
		t.Fatalf("Data=%v, want database_relation=plan database_column=id", rej.Data)
	}

	invErr := &admit.RequestInvalidError{Table: "plan_checks", Reason: admit.ReasonSchemaProtected, RowID: "r-1", Trigger: "bad_trig"}
	rej2 := DatabaseStop(shell.PlanInvalid, invErr, shell.Result{})
	if rej2.Code != "COMMAND_PLAN_INVALID" {
		t.Fatalf("Code=%q, want COMMAND_PLAN_INVALID", rej2.Code)
	}
	if rej2.Data["database_relation"] != "plan_checks" || rej2.Data["plan_reason"] != admit.ReasonSchemaProtected || rej2.Data["plan_row_id"] != "r-1" || rej2.Data["database_trigger"] != "bad_trig" {
		t.Fatalf("Data=%v, want full plan refusal fields", rej2.Data)
	}
}
