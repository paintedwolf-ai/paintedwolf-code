package command

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/personwait"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// After promotion, a program's waits on a person mark its job; one open at
// promotion is reported from then.
func TestProgramWaitsFollowTheProgramIntoTheBackground(t *testing.T) {
	clock := commandprogram.SystemClock()
	waits := &programWaits{clock: clock, budget: personwait.NewBudget(clock, 30*time.Second)}
	begun, ended := 0, 0
	job := func() func() {
		begun++
		return func() { ended++ }
	}
	endOpen := waits.BeginHumanWait()
	waits.promoted(job)
	if begun != 1 || ended != 0 {
		t.Fatalf("open wait at promotion: begun=%d ended=%d", begun, ended)
	}
	endOverlap := waits.BeginHumanWait()
	endOpen()
	if begun != 1 || ended != 0 {
		t.Fatalf("overlapping wait reached the job separately: begun=%d ended=%d", begun, ended)
	}
	endOverlap()
	waits.BeginHumanWait()()
	if begun != 2 || ended != 2 {
		t.Fatalf("job waits: begun=%d ended=%d, want 2 and 2", begun, ended)
	}
}

func TestWaitedForLabels(t *testing.T) {
	limit := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		state commandprogram.WaitState
		want  string
	}{
		{
			name:  "records alone",
			state: commandprogram.WaitState{Records: true, Relations: []string{"notes"}},
			want:  "Waiting for a change in workers",
		},
		{
			name:  "records with a limit",
			state: commandprogram.WaitState{Records: true, Relations: []string{"messages"}, Until: limit},
			want:  "Waiting for a change in messages",
		},
		{
			name:  "records with a job",
			state: commandprogram.WaitState{Records: true, Relations: []string{"notes"}, Jobs: []string{"job-1"}},
			want:  "Waiting for a change in workers",
		},
		{
			name:  "two activities with different relations",
			state: commandprogram.WaitState{Records: true, Relations: []string{"messages", "notes"}},
			want:  "Waiting for a change in messages, workers",
		},
		{
			name:  "clock relation alone",
			state: commandprogram.WaitState{Records: true, Relations: []string{"elapsed"}},
			want:  "Waiting for a set time",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := waitedFor(tc.state).Label(); got != tc.want {
				t.Fatalf("waitedFor(%+v).Label() = %q, want %q", tc.state, got, tc.want)
			}
		})
	}
}

func TestProgramReceiptReflectsPhaseAdvanceEndReason(t *testing.T) {
	for _, tc := range []struct {
		name          string
		state         api.CommandProgramState
		reason        tools.ProgramEndReason
		wantEndReason tools.ProgramEndReason
		wantOutcome   string
		wantStopCode  string
		wantRefusal   bool
	}{
		{
			name:          "condition met before phase advance",
			state:         api.CommandProgramStateCompleted,
			reason:        tools.ProgramEndPhaseAdvanced,
			wantEndReason: "",
			wantOutcome:   "",
			wantStopCode:  "",
			wantRefusal:   false,
		},
		{
			name:          "unmet wait ended by phase advance",
			state:         api.CommandProgramStateInterrupted,
			reason:        tools.ProgramEndPhaseAdvanced,
			wantEndReason: tools.ProgramEndPhaseAdvanced,
			wantOutcome:   string(tools.ProgramEndPhaseAdvanced),
			wantStopCode:  "",
			wantRefusal:   false,
		},
		{
			name:          "owner interrupt keeps tool owner code",
			state:         api.CommandProgramStateInterrupted,
			reason:        "",
			wantEndReason: "",
			wantOutcome:   "",
			wantStopCode:  policycode.ToolOwnerInterrupted.String(),
			wantRefusal:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := ProgramOutcome{
				ProgramID: "prog-1",
				State:     tc.state,
			}
			if tc.state == api.CommandProgramStateInterrupted {
				in.Status = 130
				in.StopCode = policycode.ToolOwnerInterrupted.String()
				in.Refusal = &ProgramRefusal{Code: policycode.ToolOwnerInterrupted.String(), Feedback: "interrupted"}
			}
			receipt, err := recordedReceiptFor(in, true, tc.state, tc.reason)
			if err != nil {
				t.Fatalf("recordedReceiptFor: %v", err)
			}
			if receipt.EndReason != tc.wantEndReason {
				t.Fatalf("EndReason = %q, want %q", receipt.EndReason, tc.wantEndReason)
			}
			var decoded ProgramOutcome
			if err := json.Unmarshal([]byte(receipt.Result), &decoded); err != nil {
				t.Fatalf("decode receipt: %v", err)
			}
			if decoded.Outcome != tc.wantOutcome || decoded.StopCode != tc.wantStopCode || (decoded.Refusal != nil) != tc.wantRefusal {
				t.Fatalf("decoded receipt = {outcome:%q stop_code:%q refusal:%v}, want {outcome:%q stop_code:%q refusal:%v}",
					decoded.Outcome, decoded.StopCode, decoded.Refusal != nil, tc.wantOutcome, tc.wantStopCode, tc.wantRefusal)
			}
		})
	}
}
