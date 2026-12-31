package command_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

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
