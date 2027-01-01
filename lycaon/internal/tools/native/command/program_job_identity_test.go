package command_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// $! is the shell's numeric job ID; receipts carry the registry handle the
// host and Den address; the registry names the job by its statement.
func TestBackgroundJobAddressesMatchTheirReaders(t *testing.T) {
	for _, tc := range []struct{ name, statement string }{
		{"external", "external -- /bin/sleep 30 &"},
		{"native", "sleep 30 &"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgramFixture(t)
			out, err := f.call(t, t.Context(), tc.statement+"\nid=$!\nkill $id\nwait $id\necho \"$id $?\"")
			testutil.FailErr(t, "run job and address it by $!", err)
			outcome := decodeOutcome(t, out)
			fields := strings.Fields(outcome.Stdout)
			if len(fields) != 2 {
				t.Fatalf("stdout %q", outcome.Stdout)
			}
			if id, err := strconv.Atoi(fields[0]); err != nil || id <= 0 {
				t.Fatalf("$! = %q, want a positive integer", fields[0])
			}
			if status, err := strconv.Atoi(fields[1]); err != nil || status <= 128 {
				t.Fatalf("wait $! status = %q, want the killed job's signal status", fields[1])
			}

			page, err := f.Recorder.ReadProgramPage(t.Context(), f.Session, outcome.ProgramID, "", 100)
			testutil.FailErr(t, "read program receipt", err)
			var handle, launch string
			for _, execution := range page.Executions {
				if execution.JobHandle != "" {
					handle, launch = execution.JobHandle, execution.ID
				}
			}
			if known, _ := f.Background.State(f.Session, handle); !known {
				t.Fatalf("receipt job handle %q is unknown to the registry", handle)
			}
			commandLine, err := f.Background.CommandLine(f.Session, handle)
			testutil.FailErr(t, "read job command line", err)
			if commandLine != tc.statement {
				t.Fatalf("job command line = %q, want %q", commandLine, tc.statement)
			}

			var activity string
			for _, candidate := range page.Activities {
				if candidate.JobHandle == handle {
					activity = candidate.ID
				}
			}
			scoped, err := f.Recorder.ReadProgramActivityPage(t.Context(), f.Session, outcome.ProgramID, activity, "", 100)
			testutil.FailErr(t, "read launch activity", err)
			var jobWork bool
			for _, execution := range scoped.Executions {
				jobWork = jobWork || execution.ID != launch
			}
			if !jobWork {
				t.Fatalf("launch activity omits its job's executions: %+v", scoped.Executions)
			}
		})
	}
}

// stopFixture runs real jobs behind the real approval path, with every stop
// asked about once per action.
type stopFixture struct {
	*askComposedFixture
	cards *pipelineCheckpointMgr
}

func newStopFixture(t *testing.T, effect settings.ApprovalEffect) stopFixture {
	t.Helper()
	var rules []settings.ApprovalRule
	if effect != "" {
		rules = []settings.ApprovalRule{{Category: settings.ApprovalCategoryTool, Pattern: "process_signal", Effect: effect}}
	}
	af, mgr := newPipelineApprovalFixtureWith(t, rules, []string{"process_signal"})
	mgr.once = true
	af.Runtime.Clock = programtest.NewManualClock()
	af.Runtime.Executor.Approvals.SetStoppedJobsResolver(af.Runtime.Supervisor.HeldJobs)
	af.Runtime.Executor.Approvals.SetApprovalExplainer(jobExplainer{})
	return stopFixture{askComposedFixture: af, cards: mgr}
}

func (f stopFixture) run(t *testing.T, line string) command.ProgramOutcome {
	t.Helper()
	out, err := f.Invoke(t, t.Context(), "command", map[string]any{"command": line}, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		return f.Runtime.Executor.Invoke(ctx, "command", args, tc)
	})
	testutil.FailErr(t, "run "+line, err)
	return decodeOutcome(t, out)
}

func (f stopFixture) start(t *testing.T, line string) string {
	t.Helper()
	f.run(t, line+" &")
	for _, job := range f.Background.ActiveJobs(f.Session) {
		if text, _ := f.Background.CommandLine(f.Session, job.Handle); strings.Contains(text, line) {
			return job.Handle
		}
	}
	t.Fatalf("%s is not running", line)
	return ""
}

func (f stopFixture) running(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, job := range f.Background.ActiveJobs(f.Session) {
		text, _ := f.Background.CommandLine(f.Session, job.Handle)
		out = append(out, strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), "&")))
	}
	slices.Sort(out)
	return out
}

// wantCards checks how many cards were shown and which of the two programs
// each said would stop.
func (f stopFixture) wantCards(t *testing.T, want ...[]string) {
	t.Helper()
	f.cards.mu.Lock()
	defer f.cards.mu.Unlock()
	var got [][]string
	for _, plan := range f.cards.plans {
		var named []string
		for _, line := range []string{"sleep 60", "sleep 61"} {
			if strings.Contains(plan.Presentation.Impact, line) {
				named = append(named, line)
			}
		}
		got = append(got, named)
	}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("cards name %q, want %q", got, want)
	}
}

// wantRunning waits for requested stops to settle: a stop is not proof of exit.
func (f stopFixture) wantRunning(t *testing.T, want ...string) {
	t.Helper()
	testutil.WaitFor(t, "running: "+strings.Join(want, ", "), func() bool { return slices.Equal(f.running(t), want) })
}

// Whatever starts while the card is open, the stop reaches the program the
// card named and no other.
func TestStopReachesTheProgramItsCardNamed(t *testing.T) {
	for _, stop := range []string{"kill %%", "kill %+", "kill %1", "kill $!", "pkill -f 'sleep 6'"} {
		t.Run(stop, func(t *testing.T) {
			f := newStopFixture(t, settings.ApprovalEffectAsk)
			line := stop
			if stop == "kill $!" {
				line = "sleep 60 & kill $!"
			} else {
				f.start(t, "sleep 60")
			}
			f.cards.whileOpen = func() { f.start(t, "sleep 61") }
			out := f.run(t, line)
			if out.Status != 0 || out.Refusal != nil {
				t.Fatalf("stop = %+v", out)
			}
			f.wantCards(t, []string{"sleep 60"})
			f.wantRunning(t, "sleep 61")
		})
	}
}

// A kill names what it signaled and leaves nothing uncertain. The end it asked
// for is then told as a stop of the agent, not as a refusal.
func TestAKillNamesItsTargetAndItsEndIsNoFailure(t *testing.T) {
	for _, stop := range []string{"kill HANDLE", "kill -s INT HANDLE", "pkill -f 'sleep 6'"} {
		t.Run(stop, func(t *testing.T) {
			f := newStopFixture(t, "")
			handle := f.start(t, "sleep 60")
			out := f.run(t, strings.Replace(stop, "HANDLE", handle, 1))
			signal := "TERM"
			if strings.Contains(stop, "INT") {
				signal = "INT"
			}
			want := []tools.SignaledProgram{{Handle: handle, Command: "sleep 60 &", Signal: signal}}
			if out.Status != 0 || out.UncertainEffects != 0 || out.CompletedEffects != 1 || !slices.Equal(out.Signaled, want) || out.OmittedSignaled != 0 {
				t.Fatalf("stop = %+v, want signaled %+v and no uncertain effect", out, want)
			}
			_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, handle)
			testutil.FailErr(t, "wait for the stopped job", err)
			var end bgprocess.Completion
			testutil.WaitFor(t, "the end of "+handle, func() (ok bool) { end, ok = f.Completion(handle); return ok })
			report := processcontrol.CommandCompletionDigest(end)
			if !strings.Contains(report, "termination=stopped_by_agent") || strings.Contains(report, "TOOL_OWNER_INTERRUPTED") || strings.Contains(report, "Rejected") || strings.Contains(report, "exec_failure") {
				t.Fatalf("end of the stopped job: %s", report)
			}
		})
	}
}

// A receipt names a bounded number of signaled programs and counts the rest.
func TestAKillOfManyCountsTheTargetsItDoesNotName(t *testing.T) {
	f := newStopFixture(t, "")
	const jobs = 10
	for range jobs {
		f.run(t, "sleep 60 &")
	}
	out := f.run(t, "pkill -f 'sleep 60'")
	if out.Status != 0 || len(out.Signaled) == 0 || len(out.Signaled)+out.OmittedSignaled != jobs || out.OmittedSignaled == 0 {
		t.Fatalf("stop of %d jobs names %d and omits %d", jobs, len(out.Signaled), out.OmittedSignaled)
	}
	f.wantRunning(t)
}

// A job of the same line does not exist when the command is reviewed. The card
// waits for it and names no earlier job.
func TestStopOfAJobStartedInTheSameLineNamesThatJob(t *testing.T) {
	f := newStopFixture(t, settings.ApprovalEffectAsk)
	f.start(t, "sleep 60")
	if out := f.run(t, "sleep 61 & kill %%"); out.Status != 0 {
		t.Fatalf("stop = %+v", out)
	}
	f.wantCards(t, []string{"sleep 61"})
	f.wantRunning(t, "sleep 60")
}

// The program ends while its card is open. Its number and place pass to
// another, which must not stop.
func TestStopOfAProgramThatEndedMeanwhileStopsNothing(t *testing.T) {
	for _, stop := range []string{"handle", "kill %%", "kill %1", "pkill -f 'sleep 6'"} {
		t.Run(stop, func(t *testing.T) {
			f := newStopFixture(t, settings.ApprovalEffectAsk)
			handle := f.start(t, "sleep 60")
			line := stop
			if stop == "handle" {
				line = "kill " + handle
			}
			f.cards.whileOpen = func() {
				f.end(t, handle)
				f.start(t, "sleep 61")
			}
			out := f.run(t, line)
			if out.Status != 1 || out.Refusal != nil || out.Stderr == "" {
				t.Fatalf("stop of an ended program = %+v", out)
			}
			f.wantCards(t, []string{"sleep 60"})
			f.wantRunning(t, "sleep 61")
		})
	}
}

func (f stopFixture) end(t *testing.T, handle string) {
	t.Helper()
	_, err := f.Background.Lifecycle.Stop(f.Session, handle, bgprocess.TerminationStoppedByUser)
	testutil.FailErr(t, "end job", err)
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, handle)
	testutil.FailErr(t, "wait for ended job", err)
}

// With nothing left to stop there is nothing to approve.
func TestStopWithNothingLeftAsksNothing(t *testing.T) {
	f := newStopFixture(t, settings.ApprovalEffectAsk)
	handle := f.start(t, "sleep 60")
	f.end(t, handle)
	f.start(t, "sleep 61")
	for _, line := range []string{"kill " + handle, "pkill -f 'sleep 7'"} {
		if out := f.run(t, line); out.Status != 1 || out.Refusal != nil {
			t.Errorf("%s = %+v", line, out)
		}
	}
	f.wantCards(t)
	f.wantRunning(t, "sleep 61")
}

func TestStopWithoutARuleAsksNothing(t *testing.T) {
	f := newStopFixture(t, "")
	f.start(t, "sleep 60")
	f.start(t, "sleep 61")
	if out := f.run(t, "kill %1; pkill -f 'sleep 61'"); out.Status != 0 {
		t.Fatalf("stop = %+v", out)
	}
	f.wantCards(t)
	f.wantRunning(t)
}

// A card covers the targets it named. One known only when its stage is
// reached is asked about there.
func TestStopCardCoversOnlyTheTargetsItNamed(t *testing.T) {
	for name, tc := range map[string]struct {
		line  string
		cards [][]string
	}{
		"known":     {"kill A; kill B", [][]string{{"sleep 60", "sleep 61"}}},
		"variable":  {"OTHER=B; kill A $OTHER", [][]string{{"sleep 60", "sleep 61"}}},
		"later":     {"kill A; OTHER=B; kill $OTHER", [][]string{{"sleep 60"}, {"sleep 61"}}},
		"evaluated": {`kill A; OTHER=B; eval "kill $OTHER"`, [][]string{{"sleep 60"}, {"sleep 61"}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStopFixture(t, settings.ApprovalEffectAsk)
			line := strings.NewReplacer("A", f.start(t, "sleep 60"), "B", f.start(t, "sleep 61"), "OTHER", "OTHER").Replace(tc.line)
			if out := f.run(t, line); out.Status != 0 {
				t.Fatalf("stop = %+v", out)
			}
			f.wantCards(t, tc.cards...)
			f.wantRunning(t)
		})
	}
}
