package command

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/personwait"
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
