package bgprocess

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

// failRefusedStage ends one stage of the program in handle that was refused
// operation and failed.
func failRefusedStage(r *Registry, handle, program, operation string) {
	r.AttachProgramStage("session", handle, appliedStage(&recordingLease{}))(refusedEnd(program, operation))
}

func refusedEnd(program, operation string) StageEnd {
	refusals := confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
		{Operation: operation, Target: "com.example.agent", Process: program, Count: 1, Recovery: confine.RecoverHostExecution},
	}}
	return StageEnd{Refusals: refusals, Programs: confine.ProgramRefusals{Failed: confine.RefusedPrograms{
		{Program: program, Commands: []string{program + " --run"}, Refusals: refusals},
	}}}
}

// A job tells of a refused program that failed once it goes on after it: once for
// each program and operation, and never for a refusal alone.
func TestAJobTellsOfEachFailureOnceItGoesOn(t *testing.T) {
	notices := newNoticeRecorder()
	r := NewRegistry(DefaultConfig(), Hooks{Refused: notices.publish})
	handle, _ := runningProgram(t, r, ProgramHistory{Boundary: confine.Boundary{Applied: true}})
	goesOn := func() { r.ProgramWentOn(t.Context(), "session", handle) }
	untold := func(want int) {
		t.Helper()
		if _, _, got, ok := r.RefusalObservation("session", handle); !ok || got != want {
			t.Fatalf("untold failures = %d (%v), want %d", got, ok, want)
		}
	}

	lease := &recordingLease{}
	lease.refuse("mach-lookup", "com.example.agent", confine.RecoverHostExecution)
	settle := r.AttachProgramStage("session", handle, appliedStage(lease))
	goesOn()
	settle(StageEnd{Refusals: lease.Refusals()})
	goesOn()
	notices.none(t)
	untold(0)

	failRefusedStage(r, handle, "probe", "mach-lookup")
	notices.none(t)
	untold(0)
	goesOn()
	if notice := notices.next(t); notice.Handle != handle {
		t.Fatalf("notice = %+v", notice)
	}
	untold(1)
	obs, failures, _, _ := r.RefusalObservation("session", handle)
	if failures != 1 || !obs.Running || len(obs.RefusedFailed) != 1 {
		t.Fatalf("observation = %+v, failures %d", obs, failures)
	}
	r.Output.NoteFailuresTold("session", handle, failures)
	untold(0)

	failRefusedStage(r, handle, "probe", "mach-lookup")
	goesOn()
	notices.none(t)
	for _, other := range [][2]string{{"probe", "network-bind"}, {"signer", "mach-lookup"}} {
		failRefusedStage(r, handle, other[0], other[1])
		goesOn()
		notices.next(t)
		_, failures, _, _ = r.RefusalObservation("session", handle)
		r.Output.NoteFailuresTold("session", handle, failures)
	}
	notices.none(t)
}

// A failure that comes after a notice was written is offered once that notice
// has arrived.
func TestADeliveredNoticeOffersTheFailuresItLeftOut(t *testing.T) {
	notices := newNoticeRecorder()
	r := NewRegistry(DefaultConfig(), Hooks{Refused: notices.publish})
	handle, _ := runningProgram(t, r, ProgramHistory{Boundary: confine.Boundary{Applied: true}})
	for _, program := range []string{"probe", "signer"} {
		failRefusedStage(r, handle, program, "mach-lookup")
		r.ProgramWentOn(t.Context(), "session", handle)
		notices.next(t)
	}
	r.Output.NoteFailuresTold("session", handle, 1)
	notices.next(t)
	r.Output.NoteFailuresTold("session", handle, 2)
	notices.none(t)
	if _, ok := r.UntoldRefusalNotice("session", handle); ok {
		t.Fatal("a job whose failures were all told of has a notice")
	}
}

func TestOnlyAVisibleRunningJobTellsOfAFailure(t *testing.T) {
	failed := refusedEnd("probe", "mach-lookup").Programs
	for _, tc := range []struct {
		name string
		proc *Process
		want int
	}{
		{"running", &Process{running: true}, 1},
		{"foreground", &Process{running: true, silent: true}, 0},
		{"discarded", &Process{running: true, processRuntimeState: processRuntimeState{discarded: true}}, 0},
		{"ended", &Process{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			notices := newNoticeRecorder()
			r := NewRegistry(DefaultConfig(), Hooks{Refused: notices.publish})
			tc.proc.Handle, tc.proc.SessionID, tc.proc.kind = "job", "session", processKindProgram
			tc.proc.program.refused = failed
			r.jobs.sessions["session"] = map[string]*Process{"job": tc.proc}
			r.ProgramWentOn(t.Context(), "session", "job")
			if _, untold := r.UntoldRefusalNotice("session", "job"); untold != (tc.want > 0) || len(notices.notices) != tc.want {
				t.Fatalf("notices = %d, untold = %t, want %d", len(notices.notices), untold, tc.want)
			}
		})
	}
}

// A job's time is the same while it runs and at its end: neither counts what it
// waited on a person.
func TestARunningJobAndItsEndCountTheSameTime(t *testing.T) {
	completions := make(chan Completion, 1)
	r := NewRegistry(DefaultConfig(), Hooks{Complete: func(_ context.Context, completion Completion) { completions <- completion }})
	handle, _ := runningProgram(t, r, ProgramHistory{})
	proc, err := r.jobs.lookup("session", handle)
	testutil.FailErr(t, "look up program job", err)
	r.jobs.mu.Lock()
	proc.startedAt, proc.personWaited = proc.startedAt.Add(-3*time.Hour), 2*time.Hour
	r.jobs.mu.Unlock()
	running := r.RunTime("session", handle)
	_, err = r.Lifecycle.Stop("session", handle, TerminationStoppedByAgent)
	testutil.FailErr(t, "stop program job", err)
	ended := (<-completions).RunTime()
	if running < time.Hour || running > ended || ended >= 2*time.Hour {
		t.Errorf("the job ran %s, and %s at its end", running, ended)
	}
}
