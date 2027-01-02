package workerroster_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRosterVarsSeparateTerminalStatusAndKeepParkedReasonVerbatim(t *testing.T) {
	roster := workerroster.Roster{
		Rows: []workerroster.Row{
			{
				Name:   "scout-1",
				Agent:  "explorer",
				State:  api.WorkerStateIdle,
				Result: &workerroster.Result{Handle: "res-1", Status: "partial", Disposition: "accounted"},
			},
			{
				Name:         "scout-parked-generic",
				Agent:        "explorer",
				State:        api.WorkerStateWorking,
				Reason:       workerstate.ReasonParked,
				ParkedReason: "Waiting",
			},
			{
				Name:         "scout-parked-real",
				Agent:        "explorer",
				State:        api.WorkerStateWorking,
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
	// The reason is the model's park argument, presented as written.
	for i, want := range map[int]string{1: "Waiting", 2: "command: go test"} {
		if got, _ := vars[i]["parked_reason"].(string); got != want {
			t.Fatalf("parked_reason = %q, want %q", got, want)
		}
	}
}
