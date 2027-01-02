package command_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// observedWaits passes a program's waits to the host and keeps the last one.
type observedWaits struct {
	commandprogram.ProgramWaits
	mu      sync.Mutex
	state   commandprogram.WaitState
	waiting int
}

func (w *observedWaits) Block(ctx context.Context, state commandprogram.WaitState) (func(), error) {
	unblock, err := w.ProgramWaits.Block(ctx, state)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.state, w.waiting = state, w.waiting+1
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		w.waiting--
		w.mu.Unlock()
		unblock()
	}, nil
}

func (w *observedWaits) current() (commandprogram.WaitState, bool) {
	if w == nil {
		return commandprogram.WaitState{}, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state, w.waiting > 0
}

// resumeFixture runs submitted text through the real evaluator on a clock the
// test moves. Each program stores its waits from its own goroutine.
type resumeFixture struct {
	*parkFixture
	waits atomic.Pointer[observedWaits]
}

func newResumeFixture(t *testing.T) *resumeFixture {
	t.Helper()
	f := &resumeFixture{parkFixture: &parkFixture{Fixture: programtest.New(t, programtest.Options{
		Publication: func(dir string) commandprogram.OutputPublication { return fileOutputPublication{dir: dir} },
	}), clock: programtest.NewManualClock(), parking: newRecordingParking()}}
	f.Runtime.Clock, f.Runtime.Parking = f.clock, f.parking
	f.Runtime.Evaluate = func(ctx context.Context, plan commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		waits := &observedWaits{ProgramWaits: ports.Waits}
		f.waits.Store(waits)
		ports.Waits = waits
		return commandprogram.Evaluate(ctx, plan, ports)
	}
	testutil.FailErr(t, "create a directory to enter", os.MkdirAll(filepath.Join(f.Dir, "sub", "a"), 0o755))
	testutil.FailErr(t, "create a second directory to enter", os.MkdirAll(filepath.Join(f.Dir, "sub", "b"), 0o755))
	return f
}

// park runs source until its call parks, and returns what it waits for.
func (f *resumeFixture) park(t *testing.T, source string) (*recordedPark, commandprogram.WaitState) {
	t.Helper()
	return f.parkIn(t, source, "")
}

// parkIn runs source with optional cwd until its call parks.
func (f *resumeFixture) parkIn(t *testing.T, source, cwd string) (*recordedPark, commandprogram.WaitState) {
	t.Helper()
	f.waits.Store(nil)
	before := f.parking.count()
	args := map[string]any{"command": source}
	if cwd != "" {
		args["cwd"] = cwd
	}
	done := f.start(t, args)
	var parked *recordedPark
	for parked == nil {
		select {
		case parked = <-f.parking.parked:
		case result := <-done:
			select {
			case parked = <-f.parking.parked:
			default:
				t.Fatalf("%s ended without parking: %s %v", source, result.content, result.err)
			}
		case <-time.After(time.Millisecond):
			// A wait with no time of its own parks when the inline budget ends;
			// a short sleep before the parked wait needs the manual clock moved.
			for _, due := range f.clock.TimersDue() {
				if due == toolcontract.ProgramInlineWait && f.parking.count() == before && f.jobWait() {
					f.clock.Advance(due)
					break
				}
				if due < toolcontract.ProgramInlineWait && f.shortSleep() {
					f.clock.Advance(due)
					break
				}
			}
		}
	}
	state, _ := f.waits.Load().current()
	return parked, state
}

func (f *resumeFixture) shortSleep() bool {
	state, waiting := f.waits.Load().current()
	return waiting && !state.Until.IsZero() && state.Until.Sub(f.clock.Now()) < toolcontract.ProgramInlineWait
}

func (f *resumeFixture) jobWait() bool {
	state, waiting := f.waits.Load().current()
	return waiting && state.Until.IsZero() && len(state.Jobs) > 0
}

// end moves the clock from timer to timer until the parked program ends.
func (f *resumeFixture) end(t *testing.T, parked *recordedPark) command.ProgramOutcome {
	t.Helper()
	for {
		select {
		case settled := <-parked.settled:
			testutil.FailErr(t, "settle program", settled.err)
			return decodeOutcome(t, settled.result)
		case <-time.After(time.Millisecond):
			if _, waiting := f.waits.Load().current(); waiting {
				if due := f.clock.TimersDue(); len(due) > 0 {
					f.clock.Advance(due[0])
				}
			}
		}
	}
}

// interrupted is what a program printed up to its interruption, the wait it
// was in and the way to continue it.
func (f *resumeFixture) interrupted(t *testing.T, source string, after time.Duration) (command.ProgramOutcome, commandprogram.WaitState) {
	t.Helper()
	return f.interruptedIn(t, source, "", after)
}

func (f *resumeFixture) interruptedIn(t *testing.T, source, cwd string, after time.Duration) (command.ProgramOutcome, commandprogram.WaitState) {
	t.Helper()
	parked, state := f.parkIn(t, source, cwd)
	f.clock.Advance(after)
	outcome := decodeOutcome(t, parked.park.Interrupt(t.Context()).Result)
	if (outcome.State != "interrupted" && outcome.State != "running") || outcome.Resume == nil || (outcome.Resume.Command == "") == (outcome.Resume.Unavailable == "") {
		t.Fatalf("interrupting %q (cwd=%q) gave %+v with resume %+v", source, cwd, outcome.State, outcome.Resume)
	}
	return outcome, state
}

// requireResumes interrupts source and requires that the command it leaves
// waits for the same thing until the same moment, and that both parts together
// print and return what the program does undisturbed.
func requireResumes(t *testing.T, source string, after time.Duration) {
	t.Helper()
	requireResumesIn(t, source, "", after)
}

func requireResumesIn(t *testing.T, source, cwd string, after time.Duration) {
	t.Helper()
	requireResumesOn(t, newResumeFixture, source, cwd, after)
}

func requireResumesOn(t *testing.T, start func(*testing.T) *resumeFixture, source, cwd string, after time.Duration) {
	t.Helper()
	whole := start(t)
	parked, _ := whole.parkIn(t, source, cwd)
	want := whole.end(t, parked)

	f := start(t)
	first, waited := f.interruptedIn(t, source, cwd, after)
	if first.Resume.Command == "" {
		t.Fatalf("%q (cwd=%q) has no resume command: %s", source, cwd, first.Resume.Unavailable)
	}
	if first.Resume.Cwd != cwd {
		t.Fatalf("%q (cwd=%q) resume.cwd = %q, want %q", source, cwd, first.Resume.Cwd, cwd)
	}
	resumed, state := f.parkIn(t, first.Resume.Command, first.Resume.Cwd)
	untilOK := state.Until.Equal(waited.Until) || (len(state.Jobs) > 0 && state.Until.IsZero())
	if !slices.Equal(state.Jobs, waited.Jobs) || !untilOK {
		t.Fatalf("%q waited for %+v, but %q waits for %+v", source, waited, first.Resume.Command, state)
	}
	rest := f.end(t, resumed)
	got := strings.ReplaceAll(first.Stdout+rest.Stdout, f.Dir, whole.Dir)
	stateOK := rest.State == want.State || (want.State == "running" && rest.State == "completed")
	if got != want.Stdout || rest.Status != want.Status || !stateOK {
		t.Fatalf("%q (cwd=%q) resumed by %q (cwd=%q):\ngot %q status %d %s\nwant %q status %d %s", source, cwd, first.Resume.Command, first.Resume.Cwd, got, rest.Status, rest.State, want.Stdout, want.Status, want.State)
	}
}

// resumableWaits are the forms a program can wait in.
var resumableWaits = []string{
	`sleep 600`,
	`sleep 5m 5m`,
	`n=600; sleep $n`,
	`n="300 300"; sleep $n`,
	`! sleep 600`,
	`sleep 600 && echo slept || echo not`,
	`false || sleep 600`,
	`sleep 300 | sleep 600`,
	`v=$(sleep 600)`,
	`time sleep 600`,
	`timeout 900 sleep 600`,
	`timeout 600 sleep 900`,
	`timeout -k 5 600 sleep 900`,
	`i=0; while [ $i -lt 3 ]; do i=$((i+1)); echo "$i"; sleep 600; done`,
	`i=0; until [ $i -ge 2 ]; do i=$((i+1)); echo "$i"; sleep 600; done`,
	`sleep 900 & wait $!`,
	`sleep 900 & wait "$!"`,
	`sleep 900 & job=$!; wait $job`,
	`sleep 900 & wait %1`,
	`sleep 900 & wait`,
	`sleep 700 & sleep 900 & wait %1 %2`,
	`sleep 700 & sleep 900 & wait`,
	`sleep 900 & timeout 600 wait %1`,
	`sleep 900 | read -t 600 v`,
	`d=900; s=600; timeout $d sleep $s`,
	`sleep 900 & job=$!; sleep 600; wait "$job"`,
	`sleep 900 & true; sleep 600; echo done`,
}

func TestInterruptedWaitResumesWithTheTimeLeft(t *testing.T) {
	for _, wait := range resumableWaits {
		t.Run(wait, func(t *testing.T) {
			requireResumes(t, wait+`; echo "status $?"`, 100*time.Second)
		})
	}
}

// A sleep that the session's limit cuts ends at the limit with its status,
// also when it was interrupted before.
func TestInterruptedCutSleepEndsAtTheLimit(t *testing.T) {
	limited := func(t *testing.T) *resumeFixture {
		f := newResumeFixture(t)
		f.Runtime.MaxSleep = func(context.Context, string) time.Duration { return time.Hour }
		return f
	}
	for _, source := range []string{`sleep 7200`, `sleep 1h 1h && echo slept || echo not`, `v=$(sleep 7200)`} {
		t.Run(source, func(t *testing.T) {
			requireResumesOn(t, limited, source+`; echo "status $?"`, "", 100*time.Second)
		})
	}
	t.Run("in a loop", func(t *testing.T) {
		outcome, _ := limited(t).interrupted(t, `i=0; while [ $i -lt 2 ]; do i=$((i+1)); sleep 7200; done`, 100*time.Second)
		if outcome.Resume.Unavailable != commandprogram.ResumeGapPosition {
			t.Fatalf("resume = %+v, want %s", *outcome.Resume, commandprogram.ResumeGapPosition)
		}
	})
}

func TestInterruptedProgramResumesWithItsState(t *testing.T) {
	before := []string{
		`x='two  words'`, `export x="it's"`, `x=1; unset x`, `cd sub`, `cd sub; cd ..`, `set -e`, `set -u`,
		`a=(one 'two words')`, `f() { echo "f:$1:${x-none}"; }`, `sleep 800 & true`, `true && echo early`, `IFS=:`,
	}
	after := []string{
		`echo "${x-none}"`, `echo "$PWD ${OLDPWD-none}"`, `cd -`, `echo "${a[1]-none}"`, `f() { echo again; }; f`,
		`sleep 100; echo later`, `false; echo reached`, `echo "$?"`, `y=a:b; echo $y`, `echo done`,
	}
	for seed := range int64(40) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			random := rand.New(rand.NewSource(seed))
			var program []string
			for range random.Intn(4) {
				program = append(program, before[random.Intn(len(before))])
			}
			program = append(program, resumableWaits[random.Intn(len(resumableWaits))])
			for range 1 + random.Intn(3) {
				program = append(program, after[random.Intn(len(after))])
			}
			requireResumes(t, strings.Join(program, []string{"; ", "\n"}[random.Intn(2)]), time.Duration(1+random.Intn(200))*time.Second)
		})
	}
}

// Where the rest cannot be continued exactly, the result says why.
func TestInterruptedProgramStatesWhyItCannotResume(t *testing.T) {
	for source, want := range map[string]commandprogram.ResumeGap{
		`if true; then sleep 600; echo in; fi; echo out`:                    commandprogram.ResumeGapPosition,
		`{ sleep 600; echo in; }`:                                           commandprogram.ResumeGapPosition,
		`for i in 1 2; do sleep 600; done`:                                  commandprogram.ResumeGapPosition,
		`i=0; while [ $i -lt 2 ]; do sleep 600; i=$((i+1)); done`:           commandprogram.ResumeGapPosition,
		`v=$(sleep 1; sleep 600)`:                                           commandprogram.ResumeGapPosition,
		`f() { sleep 600; }; f`:                                             commandprogram.ResumeGapPosition,
		`sleep 900 & v=$(kill $!; sleep 600)`:                               commandprogram.ResumeGapEffects,
		`trap 'echo bye' EXIT; sleep 600`:                                   commandprogram.ResumeGapState,
		`sleep 900 & timeout 600 wait`:                                      commandprogram.ResumeGapState,
		`args='900 sleep'; timeout $args 600`:                               commandprogram.ResumeGapWordForm,
		`args='900 sleep 600'; timeout $args`:                               commandprogram.ResumeGapWordForm,
		`args='-t 600'; sleep 900 | read $args v`:                           commandprogram.ResumeGapWordForm,
		`sleep 900 & sleep 600; false && { sleep 1 & }; echo "$!"`:          commandprogram.ResumeGapState,
		`sleep 900 & sleep 600; if false; then sleep 1 & fi; wait $!`:       commandprogram.ResumeGapState,
		`sleep 900 & sleep 600; (sleep 1 &); wait $!`:                       commandprogram.ResumeGapState,
		`sleep 900 & sleep 600; while false; do sleep 1 & done; wait $!`:    commandprogram.ResumeGapState,
		`sleep 900 & sleep 600; wait $!`:                                    commandprogram.ResumeGapState,
		`sleep 900 & sleep 600; wait`:                                       commandprogram.ResumeGapState,
		`f() { sleep 10 & }; sleep 900 & sleep 600; f; wait $!`:             commandprogram.ResumeGapState,
		`until test -e made; do sleep 600 > marker; done`:                   commandprogram.ResumeGapPosition,
		`sleep 600; jobs`:                                                   commandprogram.ResumeGapState,
		`sleep 600; eval 'echo hi'`:                                         commandprogram.ResumeGapState,
		`sleep 900 & wait $!; echo "a & b $!"`:                              commandprogram.ResumeGapState,
		`op=wait; sleep 900 & job=$!; sleep 600; "$op" "$job" && echo done`: commandprogram.ResumeGapState,
		`op=eval; sleep 600; "$op" 'echo hi'`:                               commandprogram.ResumeGapState,
		`op=jobs; sleep 600; command "$op"`:                                 commandprogram.ResumeGapState,
		`op=wait; sleep 900 & job=$!; sleep 600; timeout 60 "$op" "$job"`:   commandprogram.ResumeGapState,
		`opt=-k5; sleep 900 & sleep 600; timeout "$opt" 60 wait`:            commandprogram.ResumeGapState,
		`sleep 900 & sleep 600; timeout --kill-after 5 60 wait`:             commandprogram.ResumeGapState,
		`sleep 900 & sleep 600; timeout -vk 5 60 wait`:                      commandprogram.ResumeGapState,
		`op=echo; sleep 600; "$op" hi`:                                      commandprogram.ResumeGapState,
		`op=wait; f() { "$op" "$job"; }; sleep 900 & job=$!; sleep 600; f`:  commandprogram.ResumeGapState,
		"read v <<E; sleep 600\nbody\nE\necho $v":                           commandprogram.ResumeGapSource,
		`x=` + strings.Repeat("long", 2<<10) + `; sleep 600; echo "${#x}"`:  commandprogram.ResumeGapLength,
	} {
		t.Run(string(want), func(t *testing.T) {
			outcome, _ := newResumeFixture(t).interrupted(t, source, 100*time.Second)
			if outcome.Resume.Unavailable != want {
				t.Fatalf("%.80q resume %+v, want %s", source, *outcome.Resume, want)
			}
		})
	}
}

// After a restart the command comes from what the lease kept at the program's
// latest wait, with the time left then.
func TestLostProgramResumesFromItsLatestWait(t *testing.T) {
	for _, tc := range []struct {
		source string
		waits  int
		want   commandprogram.Resume
	}{
		{`x=1; sleep 600; echo "$x"`, 1, commandprogram.Resume{Command: `x=1; sleep 500s; echo "$x"`}},
		{`timeout 900 sleep 600; true`, 1, commandprogram.Resume{Command: `timeout 800s sleep 500s; true`}},
		{`sleep 600; echo between; sleep 600; echo end`, 2, commandprogram.Resume{Command: `sleep 500s; echo end`}},
		{`until test -e made; do sleep 600; done; echo made`, 3, commandprogram.Resume{Command: `sleep 500s; until test -e made; do sleep 600; done; echo made`}},
		{`sleep 900 & wait $!`, 1, commandprogram.Resume{Unavailable: commandprogram.ResumeGapJobs}},
		{`sleep 900 & job=$!; sleep 600; wait "$job"`, 1, commandprogram.Resume{Unavailable: commandprogram.ResumeGapJobs}},
		{`sleep 900 & sleep 600; wait $!`, 1, commandprogram.Resume{Unavailable: commandprogram.ResumeGapState}},
		{`sleep 900 & sleep 600; wait`, 1, commandprogram.Resume{Unavailable: commandprogram.ResumeGapState}},
		{`sleep 900 & true; sleep 600; echo done`, 1, commandprogram.Resume{Unavailable: commandprogram.ResumeGapJobs}},
		{`sleep 600; pkill sleep`, 1, commandprogram.Resume{Unavailable: commandprogram.ResumeGapJobs}},
		{`{ sleep 600; echo in; }`, 1, commandprogram.Resume{Unavailable: commandprogram.ResumeGapPosition}},
	} {
		t.Run(tc.source, func(t *testing.T) {
			f := newResumeFixture(t)
			start := f.clock.Now()
			parked, state := f.park(t, tc.source)
			for wait := 1; wait < tc.waits; wait++ {
				kept := parked.kept()
				start = state.Until
				f.clock.Advance(state.Until.Sub(f.clock.Now()))
				testutil.WaitFor(t, "the next wait on the lease", func() bool {
					next, waiting := f.waits.Load().current()
					reached := waiting && next.Until.After(state.Until) && !bytes.Equal(parked.kept(), kept)
					if reached {
						state = next
					}
					return reached
				})
			}
			f.clock.Advance(start.Add(100 * time.Second).Sub(f.clock.Now()))
			if got := f.lost(t, parked, parked.kept()); got == nil || *got != tc.want {
				t.Fatalf("after a restart: %+v, want %+v", got, tc.want)
			}
			parked.park.Interrupt(t.Context())
		})
	}
}

// A record older than the program's last execution would repeat what it did.
func TestLostProgramPastItsRecordedWaitHasNoCommand(t *testing.T) {
	f := newResumeFixture(t)
	parked, state := f.park(t, `sleep 600; echo between; sleep 600`)
	first := parked.kept()
	f.clock.Advance(state.Until.Sub(f.clock.Now()))
	testutil.WaitFor(t, "the next wait on the lease", func() bool { return !bytes.Equal(parked.kept(), first) })
	if got := f.lost(t, parked, first); got == nil || got.Unavailable != commandprogram.ResumeGapProgress {
		t.Fatalf("resume %+v", got)
	}
	parked.park.Interrupt(t.Context())
}

// lost reports the parked program as the next host does after a restart.
func (f *resumeFixture) lost(t *testing.T, parked *recordedPark, stored json.RawMessage) *commandprogram.Resume {
	t.Helper()
	_, err := f.Recorder.InterruptRunning(t.Context())
	testutil.FailErr(t, "end the program as a restart does", err)
	receipt, err := f.Runtime.LostResult(t.Context(), f.Session, parked.park.ProgramID, stored)
	testutil.FailErr(t, "report the lost program", err)
	return decodeOutcome(t, receipt.Result).Resume
}

// Generated job and directory programs either resume with output and status
// matching the undisturbed run or return no line; after a restart, no line is
// ever returned that depends on a lost job.
func TestGeneratedJobProgramsResumeOrRefuseSafely(t *testing.T) {
	// 1. Earlier-call job waited on by name, at once or after a sleep: must resume
	//    without restart, and refuse with ResumeGapJobs after restart. A bare wait
	//    covers only the jobs of its own call.
	for _, waitCmd := range []string{"wait %1; echo done", "sleep 600; wait %1; echo done"} {
		t.Run("earlier_call/"+waitCmd, func(t *testing.T) {
			f := newResumeFixture(t)
			done := f.start(t, map[string]any{"command": "sleep 900 & true"})
			res := <-done
			testutil.FailErr(t, "start earlier job", res.err)

			parked, _ := f.park(t, waitCmd)
			kept := parked.kept()
			f.clock.Advance(100 * time.Second)
			interrupted := decodeOutcome(t, parked.park.Interrupt(t.Context()).Result)
			if interrupted.Resume == nil || interrupted.Resume.Command == "" {
				t.Fatalf("earlier-call %q has no resume command: %+v", waitCmd, interrupted.Resume)
			}
			// After restart, must refuse with ResumeGapJobs.
			if got := f.lost(t, parked, kept); got == nil || got.Unavailable != commandprogram.ResumeGapJobs {
				t.Fatalf("earlier-call %q after restart = %+v, want %s", waitCmd, got, commandprogram.ResumeGapJobs)
			}
		})
	}

	// 2. Cwd and directory-movement cases (including bare cd and cd -).
	for _, tc := range []struct {
		name   string
		cwd    string
		source string
	}{
		{"cwd_bare_cd", "sub", `sleep 600; cd; pwd`},
		{"cwd_cd_dash_unset", "sub", `sleep 600; cd -; echo "status $?"`},
		{"cwd_move_then_cd_dash", "sub", `cd a; sleep 600; cd -; pwd`},
		{"cwd_move_twice_then_cd_dash", "sub", `cd a; cd ../b; sleep 600; cd -; pwd`},
		{"root_move_then_cd_dash", "", `cd sub; sleep 600; cd -; pwd`},
		{"root_move_back_then_cd_dash", "", `cd sub; cd -; sleep 600; cd -; pwd`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requireResumesIn(t, tc.source, tc.cwd, 100*time.Second)
		})
	}

	// 3. Generated combinations of job starts, functions, directories, non-literal
	//    command names, and waits.
	cwds := []string{"", "sub"}
	prefixes := []string{
		"",
		"cd a; ",
		"f() { sleep 50 & }; ",
		"op=wait; f() { \"$op\" %1; }; ",
		"op=kill; f() { command \"$op\" -0 %1; }; ",
	}
	middles := []string{
		`sleep 50 &`,
		`{ sleep 50 & }`,
		`false && { sleep 50 & }`,
		`true || { sleep 50 & }`,
		`(sleep 50 &)`,
		`if false; then sleep 50 & fi`,
		`while false; do sleep 50 & done`,
		`f`,
		`op=wait; "$op" %1`,
		`op=kill; command "$op" -0 %1`,
		`op=jobs; timeout 60 "$op"`,
		`op=eval; "$op" 'echo hi'`,
		`op=echo; "$op" hi`,
		`cd; pwd`,
		`cd -; echo "$?"`,
		`echo "a & b"`,
	}
	ends := []string{
		`echo "$!"`,
		`wait $!; echo done`,
		`wait; echo done`,
		`echo end`,
	}
	random := rand.New(rand.NewSource(4122))
	for i := range 24 {
		cwd := cwds[random.Intn(len(cwds))]
		prefix := prefixes[random.Intn(len(prefixes))]
		if cwd == "" && prefix == "cd a; " {
			prefix = "cd sub; "
		}
		mid := middles[random.Intn(len(middles))]
		if mid == "f" && !strings.Contains(prefix, "f()") {
			prefix = "f() { sleep 50 & }; " + prefix
		}
		end := ends[random.Intn(len(ends))]
		sep := "; "
		if strings.HasSuffix(mid, "&") {
			sep = " "
		}
		source := fmt.Sprintf("%ssleep 900 & sleep 600; %s%s%s", prefix, mid, sep, end)
		t.Run(fmt.Sprintf("gen_%02d", i), func(t *testing.T) {
			whole := newResumeFixture(t)
			parkedWhole, _ := whole.parkIn(t, source, cwd)
			want := whole.end(t, parkedWhole)

			f := newResumeFixture(t)
			parked, _ := f.parkIn(t, source, cwd)
			kept := parked.kept()
			f.clock.Advance(100 * time.Second)
			first := decodeOutcome(t, parked.park.Interrupt(t.Context()).Result)
			if first.Resume == nil {
				t.Fatalf("%q: nil resume", source)
			}
			if first.Resume.Command != "" {
				resumed, _ := f.parkIn(t, first.Resume.Command, first.Resume.Cwd)
				rest := f.end(t, resumed)
				got := strings.ReplaceAll(first.Stdout+rest.Stdout, f.Dir, whole.Dir)
				stateOK := rest.State == want.State || (want.State == "running" && rest.State == "completed")
				if got != want.Stdout || rest.Status != want.Status || !stateOK {
					t.Fatalf("%q (cwd=%q) resumed by %q (cwd=%q):\ngot %q status %d %s\nwant %q status %d %s", source, cwd, first.Resume.Command, first.Resume.Cwd, got, rest.Status, rest.State, want.Stdout, want.Status, want.State)
				}
			}
			// After restart, if end touches jobs ($! or wait), never return a line.
			if strings.Contains(end, "wait") || strings.Contains(end, "$!") {
				if lost := f.lost(t, parked, kept); lost == nil || lost.Command != "" {
					t.Fatalf("%q after restart returned command %+v, want unavailable", source, lost)
				}
			}
		})
	}
}

type recordedBind struct {
	command string
	bound   commandprogram.BoundArgv
}

type recordingBinder struct {
	inner commandprogram.ArgvBinder
	mu    sync.Mutex
	binds []recordedBind
}

func (b *recordingBinder) Bind(spec toolcontract.CommandSpecification, argv commandprogram.Fields) (commandprogram.BoundArgv, error) {
	bound, err := b.inner.Bind(spec, argv)
	if err == nil {
		b.mu.Lock()
		b.binds = append(b.binds, recordedBind{command: spec.Name, bound: bound})
		b.mu.Unlock()
	}
	return bound, err
}

func (b *recordingBinder) last(command string) (commandprogram.BoundArgv, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := len(b.binds) - 1; i >= 0; i-- {
		if b.binds[i].command == command {
			return b.binds[i].bound, true
		}
	}
	return commandprogram.BoundArgv{}, false
}

// Across option/value forms (separate, attached, one variable, two variables,
// quoted/unquoted, clustered flags, and bare duration), the continuation either
// binds to the same options and names with only the time updated, or is refused
// with a reason.
func TestRestatedWaitOptionMatchesThroughBinder(t *testing.T) {
	cases := []struct {
		name      string
		source    string
		targetCmd string
		wantTime  string
	}{
		{"separate", `sleep 900 | read -t 600 v`, "read", "500"},
		{"attached", `sleep 900 | read -t600 v`, "read", "500"},
		{"one_var_quoted", `opt=-t600; sleep 900 | read "$opt" v`, "read", "500"},
		{"one_var_unquoted", `opt=-t600; sleep 900 | read $opt v`, "read", "500"},
		{"one_var_split_unquoted", `opt='-t 600'; sleep 900 | read $opt v`, "read", "500"},
		{"two_vars_attached_quoted", `a=-t; b=600; sleep 900 | read "$a$b" v`, "read", "500"},
		{"two_vars_attached_unquoted", `a=-t; b=600; sleep 900 | read $a$b v`, "read", "500"},
		{"literal_plus_var_unquoted", `n=600; sleep 900 | read -t$n v`, "read", "500"},
		{"literal_plus_var_quoted", `n=600; sleep 900 | read -t"$n" v`, "read", "500"},
		{"two_vars_separate_quoted", `a=-t; b=600; sleep 900 | read "$a" "$b" v`, "read", "500"},
		{"two_vars_separate_unquoted", `a=-t; b=600; sleep 900 | read $a $b v`, "read", "500"},
		{"clustered_literal", `sleep 900 | read -rt600 v`, "read", "500"},
		{"clustered_one_var_quoted", `opt=-rt600; sleep 900 | read "$opt" v`, "read", "500"},
		{"clustered_one_var_unquoted", `opt=-rt600; sleep 900 | read $opt v`, "read", "500"},
		{"clustered_var_value", `n=600; sleep 900 | read -rt"$n" v`, "read", "500"},
		{"bare_number", `sleep 600`, "sleep", "500s"},
		{"bare_number_var_quoted", `n=600; sleep "$n"`, "sleep", "500s"},
		{"bare_number_var_unquoted", `n=600; sleep $n`, "sleep", "500s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bindRun := func(source, cwd string) (*resumeFixture, *recordedPark, *recordingBinder) {
				f := newResumeFixture(t)
				rec := &recordingBinder{}
				prev := f.Runtime.Evaluate
				f.Runtime.Evaluate = func(ctx context.Context, plan commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
					rec.inner = ports.Binder
					ports.Binder = rec
					return prev(ctx, plan, ports)
				}
				parked, _ := f.parkIn(t, source, cwd)
				return f, parked, rec
			}

			origFix, origParked, origRec := bindRun(tc.source, "")
			origFix.clock.Advance(100 * time.Second)
			outcome := decodeOutcome(t, origParked.park.Interrupt(t.Context()).Result)
			if outcome.Resume == nil {
				t.Fatalf("%q: nil resume", tc.source)
			}
			if outcome.Resume.Command == "" {
				if outcome.Resume.Unavailable == "" {
					t.Fatalf("%q: empty command without unavailable reason", tc.source)
				}
				return
			}
			origBound, ok := origRec.last(tc.targetCmd)
			if !ok {
				t.Fatalf("%q: did not record bind for %s", tc.source, tc.targetCmd)
			}

			contFix, contParked, contRec := bindRun(outcome.Resume.Command, outcome.Resume.Cwd)
			_ = contParked.park.Interrupt(t.Context())
			_ = contFix
			contBound, ok := contRec.last(tc.targetCmd)
			if !ok {
				t.Fatalf("%q -> %q: continuation did not bind %s", tc.source, outcome.Resume.Command, tc.targetCmd)
			}

			if tc.targetCmd == "read" {
				_, origRaw := origBound.Last("-r")
				_, contRaw := contBound.Last("-r")
				if origRaw != contRaw {
					t.Fatalf("%q -> %q: -r mismatch: got %v, want %v", tc.source, outcome.Resume.Command, contRaw, origRaw)
				}
				contT, ok := contBound.Last("-t")
				if !ok || len(contT.Values) != 1 || contT.Values[0].Value != tc.wantTime {
					t.Fatalf("%q -> %q: -t = (%+v, %v), want %q", tc.source, outcome.Resume.Command, contT, ok, tc.wantTime)
				}
				origOps := origBound.Operands().Values()
				contOps := contBound.Operands().Values()
				if !slices.Equal(origOps, contOps) {
					t.Fatalf("%q -> %q: operands = %v, want %v", tc.source, outcome.Resume.Command, contOps, origOps)
				}
			} else {
				contOps := contBound.Operands().Values()
				if !slices.Equal(contOps, []string{tc.wantTime}) {
					t.Fatalf("%q -> %q: sleep operands = %v, want [%s]", tc.source, outcome.Resume.Command, contOps, tc.wantTime)
				}
			}
		})
	}
}
