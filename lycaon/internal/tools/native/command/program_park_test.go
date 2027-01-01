package command_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordingParking stands in for the session's wait lease.
type recordingParking struct {
	mu          sync.Mutex
	unavailable bool
	// gate, when set, holds each park until the test opens it, then the park
	// claims the wait as the host's park does.
	gate     chan struct{}
	entering chan string
	parks    []tools.ProgramPark
	claims   []bool
	parked   chan *recordedPark
	refused  chan struct{}
}

type recordedPark struct {
	park    tools.ProgramPark
	settled chan settledProgram

	mu     sync.Mutex
	resume json.RawMessage
	// told is what the program reserved until its message is stored.
	told []func()
}

type settledProgram struct {
	result string
	shown  []api.ShownEnd
	err    error
}

func newRecordingParking() *recordingParking {
	return &recordingParking{
		entering: make(chan string, 1),
		parked:   make(chan *recordedPark, 1),
		refused:  make(chan struct{}, 2),
	}
}

func (p *recordingParking) ParkProgram(_ context.Context, _ tools.ToolContext, park tools.ProgramPark) (tools.ParkedProgram, error) {
	select {
	case p.entering <- park.ProgramID:
	default:
	}
	if p.gate != nil {
		<-p.gate
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.parks = append(p.parks, park)
	if p.unavailable {
		p.refused <- struct{}{}
		return nil, tools.ErrParkUnavailable
	}
	claimed := park.Claim()
	p.claims = append(p.claims, claimed)
	if !claimed {
		p.refused <- struct{}{}
		return nil, tools.ErrWaitEnded
	}
	parked := &recordedPark{park: park, settled: make(chan settledProgram, 1), resume: park.Resume()}
	p.parked <- parked
	return parked, nil
}

func (p *recordingParking) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.parks)
}

func (p *recordedPark) Promote(ctx context.Context, start func() (tools.PromotedProgram, error)) error {
	promoted, err := start()
	if err == nil {
		p.Settle(ctx, promoted.Result, nil, nil)
		if promoted.Delivery != nil {
			promoted.Delivery(true)
		}
	}
	return err
}

func (p *recordedPark) KeepResume(_ context.Context, resume json.RawMessage) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.resume = resume
	return nil
}

func (p *recordedPark) HoldUntilTold(release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.told = append(p.told, release)
}

// tell ends the reservations as the stored message of the wait does.
func (p *recordedPark) tell() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, release := range p.told {
		release()
	}
}

func (p *recordedPark) kept() json.RawMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resume
}

func (p *recordedPark) LeaseID() string { return "lease-" + p.park.ProgramID }
func (p *recordedPark) Settle(_ context.Context, result string, shown []api.ShownEnd, err error) {
	p.settled <- settledProgram{result: result, shown: shown, err: err}
}

type recordedRuns struct {
	mu   sync.Mutex
	runs []tools.SourceRunCapture
}

func (r *recordedRuns) RecordSourceRunEvidence(_ context.Context, _ string, _ *api.Session, tool string, run tools.SourceRunCapture) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if tool == "command" {
		r.runs = append(r.runs, run)
	}
}

func (r *recordedRuns) recorded() []tools.SourceRunCapture {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]tools.SourceRunCapture(nil), r.runs...)
}

type parkFixture struct {
	*programtest.Fixture
	clock   *programtest.ManualClock
	parking *recordingParking
	out     *tools.ToolInvocationOut
}

func newParkFixture(t *testing.T, program *programtest.WaitingProgram) *parkFixture {
	t.Helper()
	f := &parkFixture{Fixture: programtest.New(t, programtest.Options{}), clock: program.Clock, parking: newRecordingParking()}
	f.Runtime.Evaluate, f.Runtime.Clock, f.Runtime.Parking = program.Evaluate, program.Clock, f.parking
	f.Configure = func(tc *tools.ToolContext) {
		f.out = &tools.ToolInvocationOut{}
		tc.Effects.Out = f.out
	}
	return f
}

type callResult struct {
	content string
	err     error
}

func (f *parkFixture) start(t *testing.T, args map[string]any) chan callResult {
	t.Helper()
	done := make(chan callResult, 1)
	go func() {
		content, err := f.CallArgs(t, t.Context(), args)
		done <- callResult{content, err}
	}()
	return done
}

func (f *parkFixture) settledProgram(t *testing.T, parked *recordedPark) command.ProgramOutcome {
	t.Helper()
	settled := <-parked.settled
	testutil.FailErr(t, "settle parked program", settled.err)
	return decodeOutcome(t, settled.result)
}

func TestProgramParkKeepsAShortWaitInline(t *testing.T) {
	program := programtest.NewWaitingProgram(programtest.NewManualClock(), func(now time.Time) commandprogram.WaitState {
		return commandprogram.WaitState{Statement: "sleep 0.2", Until: now.Add(200 * time.Millisecond)}
	})
	f := newParkFixture(t, program)
	done := f.start(t, map[string]any{"command": "sleep 0.2"})
	<-program.Blocked
	program.EndWait()
	result := <-done
	testutil.FailErr(t, "run short wait", result.err)
	if outcome := decodeOutcome(t, result.content); outcome.State != "completed" || outcome.Stdout != "start\ndone\n" || outcome.Status != 0 {
		t.Fatalf("inline outcome %s", result.content)
	}
	if f.parking.count() != 0 || f.clock.Pending() != 0 {
		t.Fatalf("short wait parked %d times with %d timers", f.parking.count(), f.clock.Pending())
	}
	if f.out.SourceRun == nil || f.out.CommandProgram == nil || f.out.CommandProgram.State != "completed" {
		t.Fatalf("inline call effects %+v", f.out)
	}
}

func TestProgramParkKeepsThresholdWaitInlineAfterStartupOverhead(t *testing.T) {
	clock := programtest.NewManualClock()
	program := programtest.NewWaitingProgram(clock, func(now time.Time) commandprogram.WaitState {
		clock.Advance(25 * time.Millisecond)
		return commandprogram.WaitState{
			Statement: "timeout 10 cmd",
			Until:     clock.Now().Add(toolcontract.ProgramParkThreshold),
		}
	})
	f := newParkFixture(t, program)
	done := f.start(t, map[string]any{"command": "timeout 10 cmd"})
	<-program.Blocked
	program.EndWait()
	result := <-done
	testutil.FailErr(t, "run threshold wait", result.err)
	if outcome := decodeOutcome(t, result.content); outcome.State != "completed" || outcome.Stdout != "start\ndone\n" || outcome.Status != 0 {
		t.Fatalf("threshold wait outcome %s", result.content)
	}
	if f.parking.count() != 0 {
		t.Fatalf("threshold wait parked %d times, want 0", f.parking.count())
	}
}

// A parked call resumes with exactly the result the same program returns inline.
func TestProgramParkSettlesWithTheCompleteResult(t *testing.T) {
	inline := programtest.NewWaitingProgram(programtest.NewManualClock(), programtest.SleepState(time.Second))
	reference := newParkFixture(t, inline)
	referenceDone := reference.start(t, map[string]any{"command": "sleep 120; echo done"})
	<-inline.Blocked
	inline.EndWait()
	referenceResult := <-referenceDone
	testutil.FailErr(t, "run inline reference", referenceResult.err)
	want := decodeOutcome(t, referenceResult.content)

	clock := programtest.NewManualClock()
	program := programtest.NewWaitingProgram(clock, programtest.SleepState(120*time.Second))
	f := newParkFixture(t, program)
	runs := &recordedRuns{}
	f.Runtime.SourceRuns = runs
	result := <-f.start(t, map[string]any{"command": "sleep 120; echo done"})
	testutil.FailErr(t, "park waiting program", result.err)
	var parked command.ParkedProgramResult
	testutil.FailErr(t, "decode parked result", json.Unmarshal([]byte(result.content), &parked))
	recorded := <-f.parking.parked
	if parked.State != "parked" || parked.Reason != "sleep 120" || parked.LeaseID != recorded.LeaseID() || parked.WakeAt != clock.Now().Add(120*time.Second).Format(time.RFC3339) {
		t.Fatalf("parked result %s", result.content)
	}
	if recorded.park.Reason == "" || strings.Contains(recorded.park.Reason, "sleep") || recorded.park.ProgramID != parked.ProgramID {
		t.Fatalf("park request %+v", recorded.park)
	}
	if programs := f.Programs(t); len(programs) != 1 || programs[0] != "running" {
		t.Fatalf("parked program state %v", programs)
	}
	if f.out.CommandProgram == nil || f.out.CommandProgram.State != "running" || f.out.SourceRun != nil {
		t.Fatalf("parked call effects %+v", f.out)
	}

	program.EndWait()
	got := f.settledProgram(t, recorded)
	if got.State != want.State || got.Status != want.Status || got.Stdout != want.Stdout || got.Stderr != want.Stderr ||
		got.StopCode != want.StopCode || got.ExecutedChildren != want.ExecutedChildren || got.Refusal != nil || got.ProgramID != parked.ProgramID {
		t.Fatalf("parked program settled %+v, inline %+v", got, want)
	}
	if programs := f.Programs(t); programs[0] != "completed" {
		t.Fatalf("settled program state %v", programs)
	}
	if f.out.CommandProgram.State != "running" || f.out.SourceRun != nil {
		t.Fatalf("a parked program's end reached the call's effects: %+v", f.out)
	}
	if recorded := runs.recorded(); len(recorded) != 1 || recorded[0].Command != "sleep 120; echo done" || recorded[0].ExitCode != 0 || recorded[0].Verdict != api.SourceVerdictPassed {
		t.Fatalf("parked run evidence %+v", recorded)
	}
}

// A wait only jobs can end parks if it still holds the program when the
// inline budget runs out on the program clock.
func TestProgramParkParksAJobWaitWhenTheInlineBudgetEnds(t *testing.T) {
	clock := programtest.NewManualClock()
	program := programtest.NewWaitingProgram(clock, func(time.Time) commandprogram.WaitState {
		return commandprogram.WaitState{Statement: "wait %1", Jobs: []string{"bg-1"}}
	})
	f := newParkFixture(t, program)
	done := f.start(t, map[string]any{"command": "long_job & wait %1"})
	<-program.Blocked
	clock.Advance(toolcontract.ProgramParkThreshold - time.Second)
	if f.parking.count() != 0 || clock.Pending() != 2 {
		t.Fatalf("job wait parked early: %d parks, %d timers", f.parking.count(), clock.Pending())
	}
	clock.Advance(time.Second)
	result := <-done
	testutil.FailErr(t, "park job wait", result.err)
	var parked command.ParkedProgramResult
	testutil.FailErr(t, "decode parked job wait", json.Unmarshal([]byte(result.content), &parked))
	if parked.Reason != "wait %1" || parked.WakeAt != "" {
		t.Fatalf("parked job wait %s", result.content)
	}
	recorded := <-f.parking.parked
	program.EndWait()
	if outcome := f.settledProgram(t, recorded); outcome.Stdout != "start\ndone\n" {
		t.Fatalf("job wait settled %+v", outcome)
	}
}

// An interruption stops the program at its waiting statement with a typed
// outcome and the output it produced up to the stop.
func TestProgramParkInterruptStopsAtTheWaitingStatement(t *testing.T) {
	program := programtest.NewWaitingProgram(programtest.NewManualClock(), programtest.SleepState(600*time.Second))
	f := newParkFixture(t, program)
	result := <-f.start(t, map[string]any{"command": "sleep 600"})
	testutil.FailErr(t, "park long wait", result.err)
	recorded := <-f.parking.parked
	interrupted := decodeOutcome(t, recorded.park.Interrupt(t.Context()).Result)
	if interrupted.State != "interrupted" || interrupted.Status != 130 || interrupted.StopCode != policycode.ToolOwnerInterrupted.String() ||
		interrupted.Stdout != "start\n" || interrupted.Refusal == nil || interrupted.Refusal.Code != policycode.ToolOwnerInterrupted.String() {
		t.Fatalf("interrupted program %+v", interrupted)
	}
	if programs := f.Programs(t); programs[0] != "interrupted" {
		t.Fatalf("interrupted program state %v", programs)
	}
	if f.Runtime.Supervisor.Interrupt(interrupted.ProgramID) {
		t.Fatal("an ended program accepted a second interruption")
	}
}

// A program that does not unwind is reported from its receipts once its
// interruption is abandoned or its grace runs out on the program clock.
func TestProgramParkInterruptReportsAProgramThatDoesNotUnwind(t *testing.T) {
	clock := programtest.NewManualClock()
	program := programtest.NewWaitingProgram(clock, programtest.SleepState(600*time.Second))
	program.IgnoresCancel = true
	f := newParkFixture(t, program)
	result := <-f.start(t, map[string]any{"command": "sleep 600"})
	testutil.FailErr(t, "park long wait", result.err)
	recorded := <-f.parking.parked
	defer func() {
		program.EndWait()
		<-recorded.settled
	}()

	// Receipts without an end are no result until the host interrupts the program.
	unended, err := f.Runtime.ReceiptResult(t.Context(), f.Session, recorded.park.ProgramID)
	testutil.FailErr(t, "read the receipts of a program that goes on", err)
	if !unended.State.IsActive() || unended.Result != "" {
		t.Fatalf("a program that goes on is told as %+v", unended)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	abandoned := decodeOutcome(t, recorded.park.Interrupt(canceled).Result)
	if abandoned.ProgramID != recorded.park.ProgramID || abandoned.State != "running" || abandoned.StopCode != policycode.ToolOwnerInterrupted.String() {
		t.Fatalf("abandoned interruption %+v", abandoned)
	}

	reported := make(chan string, 1)
	go func() { reported <- recorded.park.Interrupt(t.Context()).Result }()
	for clock.Pending() == 0 {
		runtime.Gosched()
	}
	clock.Advance(time.Minute)
	if expired := decodeOutcome(t, <-reported); expired.State != "running" || expired.Status != 130 {
		t.Fatalf("expired interruption %+v", expired)
	}
}

func TestProgramParkStaysInlineWhenTheSessionCannotPark(t *testing.T) {
	program := programtest.NewWaitingProgram(programtest.NewManualClock(), programtest.SleepState(120*time.Second))
	f := newParkFixture(t, program)
	f.parking.unavailable = true
	done := f.start(t, map[string]any{"command": "sleep 120"})
	<-f.parking.refused
	select {
	case result := <-done:
		t.Fatalf("call returned while its program still waited: %+v", result)
	default:
	}
	program.EndWait()
	result := <-done
	testutil.FailErr(t, "run unparked program", result.err)
	if outcome := decodeOutcome(t, result.content); outcome.State != "completed" || outcome.Stdout != "start\ndone\n" {
		t.Fatalf("unparked outcome %s", result.content)
	}
}

// After host loss the program reports from its receipts, never by replay.
func TestProgramReceiptResultReportsALostProgram(t *testing.T) {
	program := programtest.NewWaitingProgram(programtest.NewManualClock(), programtest.SleepState(600*time.Second))
	f := newParkFixture(t, program)
	result := <-f.start(t, map[string]any{"command": "sleep 600"})
	testutil.FailErr(t, "park long wait", result.err)
	recorded := <-f.parking.parked
	interrupted, err := f.Recorder.InterruptRunning(t.Context())
	testutil.FailErr(t, "interrupt running receipts", err)
	if interrupted < 1 {
		t.Fatalf("host loss interrupted %d receipts", interrupted)
	}
	content, err := f.Runtime.ReceiptResult(t.Context(), f.Session, recorded.park.ProgramID)
	testutil.FailErr(t, "report lost program", err)
	lost := decodeOutcome(t, content.Result)
	if lost.ProgramID != recorded.park.ProgramID || lost.State != "interrupted" || lost.Status != 130 || lost.StopCode != policycode.ToolOwnerInterrupted.String() {
		t.Fatalf("lost program %s", content.Result)
	}
	program.EndWait()
	<-recorded.settled
	if strings.Contains(fmt.Sprint(f.Programs(t)), "completed") {
		t.Fatalf("a lost program settled after reconciliation: %v", f.Programs(t))
	}
}

// refusedWatches cannot register the watch of a job.
type refusedWatches struct{ testDerivedAdapter }

func (refusedWatches) HandoffCommand(context.Context, tools.ToolContext, string, int64) (command.DerivedCommandHandoff, bool, error) {
	return command.DerivedCommandHandoff{}, false, errors.New("the store does not answer")
}

// A parked command's receipt says how its foreground ended, whatever its & job
// does. The job runs on, and the result names it.
func TestAParkedCommandAnswersForItsForeground(t *testing.T) {
	const foreground = 300 * time.Second
	for _, job := range []struct {
		name   string
		lasts  time.Duration
		ended  bool
		refuse bool
	}{{name: "no job"}, {name: "job runs", lasts: 900 * time.Second}, {name: "job ended", lasts: 30 * time.Second, ended: true}, {name: "job without a watch", lasts: 900 * time.Second, refuse: true}} {
		for _, ending := range []string{"by itself", "interrupted", "too late", "lost"} {
			t.Run(job.name+"/"+ending, func(t *testing.T) {
				f, watches, _, _, _ := newDerivedWatchProgramHarness(t)
				if job.refuse {
					f.Runtime.SetDerivedWatches(refusedWatches{testDerivedAdapter{store: watches}})
				}
				f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = &tools.ToolInvocationOut{} }
				clock, parking := programtest.NewManualClock(), newRecordingParking()
				f.Runtime.Clock, f.Runtime.Parking = clock, parking
				unwind, evaluate := make(chan struct{}), f.Runtime.Evaluate
				if ending != "too late" {
					close(unwind)
				}
				f.Runtime.Evaluate = func(ctx context.Context, plan commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
					outcome, err := evaluate(ctx, plan, ports)
					<-unwind
					return outcome, err
				}

				source := fmt.Sprintf("echo out; sleep %d", int(foreground.Seconds()))
				if job.lasts > 0 {
					source = fmt.Sprintf("sleep %d & %s", int(job.lasts.Seconds()), source)
				}
				_, err := f.CallArgs(t, t.Context(), map[string]any{"command": source})
				testutil.FailErr(t, "park the command", err)
				recorded := <-parking.parked
				armed := func(d time.Duration) func() bool {
					return func() bool { return slices.Contains(clock.TimersDue(), d) }
				}
				testutil.WaitFor(t, "the foreground waits", armed(foreground))
				var handles []string
				if job.lasts > 0 {
					testutil.WaitFor(t, "the job waits", armed(job.lasts))
					handles = []string{f.Background.ActiveJobs(f.Session)[0].Handle}
				}
				left := foreground
				if job.ended {
					clock.Advance(job.lasts)
					left -= job.lasts
					_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, handles[0])
					testutil.FailErr(t, "wait for the job", err)
				}

				want := api.CommandProgramStateInterrupted
				status, code, stdout := 130, policycode.ToolOwnerInterrupted.String(), "out\n"
				var got tools.ProgramReceipt
				switch ending {
				case "by itself":
					want, status, code = api.CommandProgramStateCompleted, 0, ""
					clock.Advance(left)
					settled := <-recorded.settled
					testutil.FailErr(t, "settle the command", settled.err)
					// The end of its own is reported as completed by the route itself.
					got = tools.ProgramReceipt{State: api.CommandProgramStateCompleted, Result: settled.result}
				case "interrupted":
					got = recorded.park.Interrupt(t.Context())
				case "too late":
					// Its output is published only when it unwinds.
					stdout = ""
					canceled, cancel := context.WithCancel(t.Context())
					cancel()
					got = recorded.park.Interrupt(canceled)
					close(unwind)
				case "lost":
					// A restart ends the job with the host, so no job is named.
					stdout, handles = "", nil
					unseen, err := f.Runtime.ReceiptResult(t.Context(), f.Session, recorded.park.ProgramID)
					testutil.FailErr(t, "read the receipts before the restart", err)
					if !unseen.State.IsActive() || unseen.Result != "" {
						t.Fatalf("an end that no one saw is told as %+v", unseen)
					}
					_, err = f.Recorder.InterruptRunning(t.Context())
					testutil.FailErr(t, "restart", err)
					got, err = f.Runtime.ReceiptResult(t.Context(), f.Session, recorded.park.ProgramID)
					testutil.FailErr(t, "read the receipts after the restart", err)
				}
				if got.State != want || got.Result == "" {
					t.Fatalf("the foreground ended as %+v, want %s", got, want)
				}
				outcome := decodeOutcome(t, got.Result)
				var named []string
				for _, handoff := range outcome.BackgroundJobs {
					named = append(named, handoff.Handle)
					if (handoff.WatchHandle == "") != job.refuse || (handoff.WaitCondition == nil) != job.refuse {
						t.Fatalf("the job is handed off as %+v", handoff)
					}
				}
				if outcome.Status != status || outcome.StopCode != code || outcome.Stdout != stdout || !slices.Equal(named, handles) {
					t.Fatalf("the result is %s, want jobs %v", got.Result, handles)
				}
				if running := f.Background.ActiveJobs(f.Session); job.lasts > 0 && !job.ended && len(running) != 1 {
					t.Fatalf("%d jobs run on", len(running))
				}
				if ending != "by itself" {
					f.Runtime.Supervisor.Interrupt(recorded.park.ProgramID)
					<-recorded.settled
				}
			})
		}
	}
}

// A command that runs on under a handle is shown to the person as its foreground
// ended, also while an & job of it runs.
func TestAContinuedCommandIsShownAsItsForegroundEnded(t *testing.T) {
	const foreground, lasts = 300 * time.Second, 900 * time.Second
	for source, want := range map[string]api.CommandActivityState{
		"sleep 900 & sleep 300":        api.CommandActivityStateCompleted,
		"sleep 900 & sleep 300; false": api.CommandActivityStateFailed,
	} {
		t.Run(source, func(t *testing.T) {
			f, _, _, _, _ := newDerivedWatchProgramHarness(t)
			clock := programtest.NewManualClock()
			f.Runtime.Clock = clock
			done := make(chan callResult, 1)
			go func() {
				content, err := f.Call(t, t.Context(), source)
				done <- callResult{content, err}
			}()
			testutil.WaitFor(t, "the foreground, the job and the budget are timed", func() bool {
				due := clock.TimersDue()
				return slices.Contains(due, foreground) && slices.Contains(due, lasts) && slices.Contains(due, toolcontract.ProgramInlineWait)
			})
			clock.Advance(toolcontract.ProgramInlineWait)
			continued := <-done
			testutil.FailErr(t, "continue the command", continued.err)
			var running command.RunningProgramResult
			testutil.FailErr(t, "decode the continued command", json.Unmarshal([]byte(continued.content), &running))
			clock.Advance(foreground - toolcontract.ProgramInlineWait)
			_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
			testutil.FailErr(t, "wait for the command", err)

			listed := f.Background.Output.List(t.Context(), f.Session)
			at := slices.IndexFunc(listed, func(process api.BackgroundProcess) bool { return process.ProcessID == running.Handle })
			if at < 0 || listed[at].Activity == nil || listed[at].Activity.State != want {
				t.Fatalf("the command %s is listed in %+v, want %s", running.Handle, listed, want)
			}
			if active := f.Background.ActiveJobs(f.Session); len(active) != 1 {
				t.Fatalf("%d jobs run on", len(active))
			}
		})
	}
}
