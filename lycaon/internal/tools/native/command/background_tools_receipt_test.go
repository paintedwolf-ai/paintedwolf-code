package command

import (
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAttachProgramReceiptStateAndFailClosed(t *testing.T) {
	zero := 0
	two := 2

	cases := []struct {
		name      string
		snap      bgprocess.OutputSnapshot
		wantNil   bool
		wantState string
		wantStop  string
		wantCode  *int
	}{
		{
			name:    "missing_program_id_fails_closed",
			snap:    bgprocess.OutputSnapshot{ParentReceiptID: "rcpt-1"},
			wantNil: true,
		},
		{
			name:    "missing_parent_receipt_id_fails_closed",
			snap:    bgprocess.OutputSnapshot{ProgramID: "prog-1"},
			wantNil: true,
		},
		{
			name: "running_job",
			snap: bgprocess.OutputSnapshot{
				ProgramID:       "prog-1",
				ParentReceiptID: "rcpt-1",
				Output:          bgprocess.RawOutput{Running: true},
			},
			wantState: "running",
		},
		{
			name: "exited_zero_completed",
			snap: bgprocess.OutputSnapshot{
				ProgramID:         "prog-1",
				ParentReceiptID:   "rcpt-1",
				TerminationReason: bgprocess.TerminationExited,
				Output:            bgprocess.RawOutput{Running: false, ExitCode: &zero},
			},
			wantState: "completed",
			wantCode:  &zero,
		},
		{
			name: "exited_missing_exit_code_never_infers_completed",
			snap: bgprocess.OutputSnapshot{
				ProgramID:         "prog-1",
				ParentReceiptID:   "rcpt-1",
				TerminationReason: bgprocess.TerminationExited,
				Output:            bgprocess.RawOutput{Running: false, ExitCode: nil},
			},
			wantState: "failed",
		},
		{
			name: "exited_nonzero_failed",
			snap: bgprocess.OutputSnapshot{
				ProgramID:         "prog-1",
				ParentReceiptID:   "rcpt-1",
				TerminationReason: bgprocess.TerminationExited,
				Output:            bgprocess.RawOutput{Running: false, ExitCode: &two},
			},
			wantState: "failed",
			wantCode:  &two,
		},
		{
			name: "timed_out_preserves_state_and_stop_code",
			snap: bgprocess.OutputSnapshot{
				ProgramID:         "prog-1",
				ParentReceiptID:   "rcpt-1",
				TerminationReason: bgprocess.TerminationTimedOut,
				ProgramStopCode:   "COMMAND_TIMED_OUT",
				Output:            bgprocess.RawOutput{Running: false},
			},
			wantState: "timed_out",
			wantStop:  "COMMAND_TIMED_OUT",
		},
		{
			name: "stopped_by_agent_interrupted",
			snap: bgprocess.OutputSnapshot{
				ProgramID:         "prog-1",
				ParentReceiptID:   "rcpt-1",
				TerminationReason: bgprocess.TerminationStoppedByAgent,
				ProgramStopCode:   "TOOL_OWNER_INTERRUPTED",
				Output:            bgprocess.RawOutput{Running: false},
			},
			wantState: "interrupted",
			wantStop:  "TOOL_OWNER_INTERRUPTED",
		},
		{
			name: "authoritative_activity_state_preserved",
			snap: bgprocess.OutputSnapshot{
				ProgramID:         "prog-1",
				ParentReceiptID:   "rcpt-1",
				TerminationReason: bgprocess.TerminationExited,
				Activity:          &api.BackgroundProcessActivity{State: "refused"},
				ProgramStopCode:   "SANDBOX_REFUSED",
				Output:            bgprocess.RawOutput{Running: false, ExitCode: &zero},
			},
			wantState: "refused",
			wantStop:  "SANDBOX_REFUSED",
			wantCode:  &zero,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := &tools.ToolInvocationOut{}
			attachProgramReceipt(out, tc.snap)
			if tc.wantNil {
				if out.CommandProgram != nil {
					t.Fatalf("CommandProgram = %+v, want nil", out.CommandProgram)
				}
				return
			}
			if out.CommandProgram == nil {
				t.Fatal("CommandProgram = nil, want populated receipt")
			}
			if out.CommandProgram.ID != tc.snap.ProgramID || out.CommandProgram.ParentReceiptID != tc.snap.ParentReceiptID {
				t.Fatalf("identity = %+v, want ID=%q ParentReceiptID=%q", out.CommandProgram, tc.snap.ProgramID, tc.snap.ParentReceiptID)
			}
			if out.CommandProgram.State != tc.wantState {
				t.Fatalf("State = %q, want %q", out.CommandProgram.State, tc.wantState)
			}
			if out.CommandProgram.StopCode != tc.wantStop {
				t.Fatalf("StopCode = %q, want %q", out.CommandProgram.StopCode, tc.wantStop)
			}
			if (tc.wantCode == nil) != (out.CommandProgram.StatusCode == nil) || (tc.wantCode != nil && *out.CommandProgram.StatusCode != *tc.wantCode) {
				t.Fatalf("StatusCode = %v, want %v", out.CommandProgram.StatusCode, tc.wantCode)
			}
		})
	}
}
