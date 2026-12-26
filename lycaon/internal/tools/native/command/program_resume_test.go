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
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.state, w.waiting > 0
}

// resumeFixture runs submitted text through the real evaluator on a clock the
// test moves.
type resumeFixture struct {
	*parkFixture
	waits *observedWaits
}

func newResumeFixture(t *testing.T) *resumeFixture {
	t.Helper()
	f := &resumeFixture{parkFixture: &parkFixture{Fixture: programtest.New(t, programtest.Options{}), clock: programtest.NewManualClock(), parking: newRecordingParking()}}
	f.Runtime.Clock, f.Runtime.Parking = f.clock, f.parking
	f.Runtime.Evaluate = func(ctx context.Context, plan commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		waits := &observedWaits{ProgramWaits: ports.Waits}
		f.waits, ports.Waits = waits, waits
		return commandprogram.Evaluate(ctx, plan, ports)
	}
	testutil.FailErr(t, "create a directory to enter", os.Mkdir(filepath.Join(f.Dir, "sub"), 0o755))
	return f
}

// park runs source until its call parks, and returns what it waits for.
func (f *resumeFixture) park(t *testing.T, source string) (*recordedPark, commandprogram.WaitState) {
	t.Helper()
	f.waits = nil
	done := f.start(t, map[string]any{"command": source})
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
			// A wait with no time of its own parks when the inline budget ends.
			for _, due := range f.clock.TimersDue() {
				if due == toolcontract.ProgramInlineWait && f.parking.count() == 0 && f.jobWait() {
					f.clock.Advance(due)
					break
				}
			}
		}
	}
	state, _ := f.waits.current()
	return parked, state
}

func (f *resumeFixture) jobWait() bool {
	if f.waits == nil {
		return false
	}
	state, waiting := f.waits.current()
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
			if _, waiting := f.waits.current(); waiting {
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
	parked, state := f.park(t, source)
	f.clock.Advance(after)
	outcome := decodeOutcome(t, parked.park.Interrupt(t.Context()))
	if outcome.State != "interrupted" || outcome.Resume == nil || (outcome.Resume.Command == "") == (outcome.Resume.Unavailable == "") {
		t.Fatalf("interrupting %q gave %+v with resume %+v", source, outcome.State, outcome.Resume)
	}
	return outcome, state
}

// requireResumes interrupts source and requires that the command it leaves
// waits for the same thing until the same moment, and that both parts together
// print and return what the program does undisturbed.
func requireResumes(t *testing.T, source string, after time.Duration) {
	t.Helper()
	whole := newResumeFixture(t)
	parked, _ := whole.park(t, source)
	want := whole.end(t, parked)

	f := newResumeFixture(t)
	first, waited := f.interrupted(t, source, after)
	if first.Resume.Command == "" {
		t.Fatalf("%q has no resume command: %s", source, first.Resume.Unavailable)
	}
	resumed, state := f.park(t, first.Resume.Command)
	if !slices.Equal(state.Jobs, waited.Jobs) || !state.Until.Equal(waited.Until) {
		t.Fatalf("%q waited for %+v, but %q waits for %+v", source, waited, first.Resume.Command, state)
	}
	rest := f.end(t, resumed)
	got := strings.ReplaceAll(first.Stdout+rest.Stdout, f.Dir, whole.Dir)
	if got != want.Stdout || rest.Status != want.Status || rest.State != want.State {
		t.Fatalf("%q resumed by %q:\ngot %q status %d %s\nwant %q status %d %s", source, first.Resume.Command, got, rest.Status, rest.State, want.Stdout, want.Status, want.State)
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
	`sleep 900 & sleep 600; wait $!`,
	`sleep 900 & sleep 600; wait`,
	`sleep 900 | read -t 600 v`,
	`d=900; s=600; timeout $d sleep $s`,
	`sleep 900 & job=$!; sleep 600; wait "$job"`,
	`sleep 900 & wait $!; echo "a & b $!"`,
	"sleep 900 & wait $!; cat <<'EOF'\na & b\nEOF\necho \"$!\"",
	"sleep 900 & wait $!; echo hi # &\necho \"$!\"",
}

func TestInterruptedWaitResumesWithTheTimeLeft(t *testing.T) {
	for _, wait := range resumableWaits {
		t.Run(wait, func(t *testing.T) {
			requireResumes(t, wait+`; echo "status $?"`, 100*time.Second)
		})
	}
}

func TestInterruptedProgramResumesWithItsState(t *testing.T) {
	before := []string{
		`x='two  words'`, `export x="it's"`, `x=1; unset x`, `cd sub`, `cd sub; cd ..`, `set -e`, `set -u`,
		`a=(one 'two words')`, `f() { echo "f:$1:${x-none}"; }`, `sleep 800 & true`, `true && echo early`, `IFS=:`,
	}
	after := []string{
		`echo "${x-none}"`, `echo "$PWD ${OLDPWD-none}"`, `cd -`, `echo "${a[1]-none}"`, `f() { echo again; }; f`,
		`sleep 100; echo later`, `false; echo reached`, `echo "$?"`, `y=a:b; echo $y`, `sleep 50 & wait $!; echo done`,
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
		`if true; then sleep 600; echo in; fi; echo out`:                   commandprogram.ResumeGapPosition,
		`{ sleep 600; echo in; }`:                                          commandprogram.ResumeGapPosition,
		`for i in 1 2; do sleep 600; done`:                                 commandprogram.ResumeGapPosition,
		`i=0; while [ $i -lt 2 ]; do sleep 600; i=$((i+1)); done`:          commandprogram.ResumeGapPosition,
		`v=$(sleep 1; sleep 600)`:                                          commandprogram.ResumeGapPosition,
		`f() { sleep 600; }; f`:                                            commandprogram.ResumeGapPosition,
		`sleep 900 & v=$(kill $!; sleep 600)`:                              commandprogram.ResumeGapEffects,
		`trap 'echo bye' EXIT; sleep 600`:                                  commandprogram.ResumeGapState,
		`sleep 900 & timeout 600 wait`:                                     commandprogram.ResumeGapState,
		`args='900 sleep'; timeout $args 600`:                              commandprogram.ResumeGapWordForm,
		`args='900 sleep 600'; timeout $args`:                              commandprogram.ResumeGapWordForm,
		`n=600; sleep 900 | read -t$n v`:                                   commandprogram.ResumeGapWordForm,
		`sleep 900 & sleep 600; false && { sleep 1 & }; echo "$!"`:         commandprogram.ResumeGapState,
		`sleep 900 & sleep 600; if false; then sleep 1 & fi; wait $!`:      commandprogram.ResumeGapState,
		`sleep 900 & sleep 600; (sleep 1 &); wait $!`:                      commandprogram.ResumeGapState,
		`sleep 900 & sleep 600; while false; do sleep 1 & done; wait $!`:   commandprogram.ResumeGapState,
		"read v <<E; sleep 600\nbody\nE\necho $v":                          commandprogram.ResumeGapSource,
		`x=` + strings.Repeat("long", 2<<10) + `; sleep 600; echo "${#x}"`: commandprogram.ResumeGapLength,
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
		{`sleep 900 & sleep 600; wait $!`, 1, commandprogram.Resume{Unavailable: commandprogram.ResumeGapJobs}},
		{`sleep 900 & sleep 600; wait`, 1, commandprogram.Resume{Unavailable: commandprogram.ResumeGapJobs}},
		{`sleep 900 & true; sleep 600; echo done`, 1, commandprogram.Resume{Command: `sleep 500s; echo done`}},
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
					next, waiting := f.waits.current()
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
	raw, err := f.Runtime.LostResult(t.Context(), f.Session, parked.park.ProgramID, stored)
	testutil.FailErr(t, "report the lost program", err)
	return decodeOutcome(t, raw).Resume
}

// Generated job programs (from starts, $!, bare/named wait, &&, ||, braces,
// subshells, if, loops, and earlier-call jobs) either resume with output and
// status matching the undisturbed run or return no line; after a restart, no
// line is ever returned that depends on a lost job.
func TestGeneratedJobProgramsResumeOrRefuseSafely(t *testing.T) {
	// 1. Earlier-call job waited on by bare or named wait in a later call:
	//    must resume with exact job handle without restart, and refuse with
	//    ResumeGapJobs after a restart.
	for _, waitCmd := range []string{"wait; echo done", "wait %1; echo done"} {
		t.Run("earlier_call/"+waitCmd, func(t *testing.T) {
			f := newResumeFixture(t)
			// Start a background job in an earlier call.
			done := f.start(t, map[string]any{"command": "sleep 900 & true"})
			res := <-done
			testutil.FailErr(t, "start earlier job", res.err)

			parked, _ := f.park(t, waitCmd)
			kept := parked.kept()
			f.clock.Advance(100 * time.Second)
			interrupted := decodeOutcome(t, parked.park.Interrupt(t.Context()))
			if interrupted.Resume == nil || interrupted.Resume.Command == "" {
				t.Fatalf("earlier-call %q has no resume command: %+v", waitCmd, interrupted.Resume)
			}
			// After restart, must refuse with ResumeGapJobs.
			if got := f.lost(t, parked, kept); got == nil || got.Unavailable != commandprogram.ResumeGapJobs {
				t.Fatalf("earlier-call %q after restart = %+v, want %s", waitCmd, got, commandprogram.ResumeGapJobs)
			}
		})
	}

	// 2. Generated combinations of job starts, connectors, compounds, and waits.
	middles := []string{
		`sleep 50 &`,
		`{ sleep 50 & }`,
		`false && { sleep 50 & }`,
		`true || { sleep 50 & }`,
		`(sleep 50 &)`,
		`if false; then sleep 50 & fi`,
		`while false; do sleep 50 & done`,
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
		mid := middles[random.Intn(len(middles))]
		end := ends[random.Intn(len(ends))]
		source := fmt.Sprintf("sleep 900 & sleep 600; %s; %s", mid, end)
		t.Run(fmt.Sprintf("gen_%02d", i), func(t *testing.T) {
			whole := newResumeFixture(t)
			parkedWhole, _ := whole.park(t, source)
			want := whole.end(t, parkedWhole)

			f := newResumeFixture(t)
			parked, _ := f.park(t, source)
			kept := parked.kept()
			f.clock.Advance(100 * time.Second)
			first := decodeOutcome(t, parked.park.Interrupt(t.Context()))
			if first.Resume == nil {
				t.Fatalf("%q: nil resume", source)
			}
			if first.Resume.Command != "" {
				resumed, _ := f.park(t, first.Resume.Command)
				rest := f.end(t, resumed)
				got := strings.ReplaceAll(first.Stdout+rest.Stdout, f.Dir, whole.Dir)
				if got != want.Stdout || rest.Status != want.Status || rest.State != want.State {
					t.Fatalf("%q resumed by %q:\ngot %q status %d %s\nwant %q status %d %s", source, first.Resume.Command, got, rest.Status, rest.State, want.Stdout, want.Status, want.State)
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
