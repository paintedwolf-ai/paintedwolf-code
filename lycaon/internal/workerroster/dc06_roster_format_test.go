package workerroster_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
)

func TestRosterVarsSeparateTerminalStatusAndNormalizeParkedSubject(t *testing.T) {
	roster := workerroster.Roster{
		Rows: []workerroster.Row{
			{
				Name:   "scout-1",
				Agent:  "explorer",
				State:  workerstate.Idle,
				Result: &workerroster.Result{Handle: "res-1", Status: "partial", Disposition: "accounted"},
			},
			{
				Name:         "scout-parked-generic",
				Agent:        "explorer",
				State:        workerstate.Working,
				Reason:       workerstate.ReasonParked,
				ParkedReason: "Waiting",
			},
			{
				Name:         "scout-parked-real",
				Agent:        "explorer",
				State:        workerstate.Working,
				Reason:       workerstate.ReasonParked,
				ParkedReason: "command: go test",
			},
		},
	}

	vars := roster.Vars()
	if len(vars) != 3 {
		t.Fatalf("len(vars) = %d, want 3", len(vars))
	}
	if got := vars[0]["result_status"]; got != "partial" {
		t.Fatalf("result_status = %v, want partial", got)
	}
	if got := vars[0]["result_disposition"]; got != "accounted" {
		t.Fatalf("result_disposition = %v, want accounted", got)
	}
	if got, _ := vars[1]["parked_reason"].(string); got != "" {
		t.Fatalf("generic parked_reason = %q, want empty (no duplicated Waiting)", got)
	}
	if got, _ := vars[2]["parked_reason"].(string); !strings.EqualFold(got, "command: go test") {
		t.Fatalf("real parked_reason = %q, want %q", got, "command: go test")
	}
}
