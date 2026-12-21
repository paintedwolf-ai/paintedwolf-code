package toolhost

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
)

func TestDatabaseStopRecordsCopyRefused(t *testing.T) {
	cause := &shell.StatementError{
		Index: 2,
		Err: &shell.CopyRefusedError{
			Relations: []string{"messages", "observations"},
			Target:    "notes",
		},
	}
	stop := DatabaseStop(shell.RecordsCopyRefused, cause, shell.Result{Status: 1})
	if stop.Code != "COMMAND_RECORDS_COPY_REFUSED" {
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
