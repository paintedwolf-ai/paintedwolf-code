//go:build unix

package command_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/watchcommand"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"github.com/lycaon/lycaon/pkg/api"
)

// onlyLedgerJob is the session's one & job, running or exited.
func onlyLedgerJob(t *testing.T, f *programFixture) string {
	t.Helper()
	jobs := f.Background.LedgerJobs(f.Session)
	if len(jobs) != 1 {
		t.Fatalf("expected one & job, ledger %+v", jobs)
	}
	return jobs[0].Handle
}

func comparisonFixture(t *testing.T) *programFixture {
	t.Helper()
	return &programFixture{programtest.New(t, programtest.Options{
		Natives: func(string) map[string]command.NativeOperation {
			grep := command.NativeOperation{Tool: "grep", Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				bound, err := commandprogram.CatalogBinder{}.Bind(catalogSpec("grep"), request.Argv)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Review: bound.Review("grep"), Invoke: func(context.Context, tools.ToolContext, commandprogram.Streams) (toolcontract.ProducerResult, error) {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, PublicationBasis: toolcontract.NativeComparisonPublication, EffectCertainty: toolcontract.EffectNone}, nil
				}}, nil
			}}
			return map[string]command.NativeOperation{"grep": grep}
		},
	})}
}

func TestRepeatedNativeComparisonsKeepTheirStatusWithoutCountingAsFailures(t *testing.T) {
	f := comparisonFixture(t)
	f.Runtime.FailureTracker = command.NewCommandFailureTracker()
	for range 4 {
		out, err := f.call(t, t.Context(), "grep missing file.txt")
		testutil.FailErr(t, "run comparison", err)
		if outcome := decodeOutcome(t, out); outcome.State != api.CommandProgramStateCompleted || outcome.Status != 1 {
			t.Fatalf("comparison = %+v, want a completed no-match", outcome)
		}
	}
}

func TestBackgroundActivityPreservesClassifiedComparisonStatus(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		state        api.CommandActivityState
	}{
		{"native no-match", "grep missing file.txt &", "completed"},
		{"ordinary nonzero", "external -- /bin/sh -c 'exit 1' &", "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := comparisonFixture(t)
			_, err := f.call(t, t.Context(), tc.source)
			testutil.FailErr(t, "launch background job", err)
			handle := onlyLedgerJob(t, f)
			_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, handle)
			testutil.FailErr(t, "wait for background job", err)
			output, err := f.Background.Output.ReadOutput(t.Context(), f.Session, handle)
			testutil.FailErr(t, "read settled background output", err)
			if output.ExitCode == nil || *output.ExitCode != 1 || output.Activity == nil || output.Activity.State != tc.state {
				t.Fatalf("background output = %+v, want status 1 and activity %s", output, tc.state)
			}
		})
	}
}

// The call whose result shows how a job ended says so, once the job has ended.
func TestTheResultThatShowsAJobsEndSaysSo(t *testing.T) {
	f := newProgramFixture(t)
	shown := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = shown }
	out, err := f.call(t, t.Context(), "external -- /bin/sh -c 'exit 3' &\nwait $!")
	testutil.FailErr(t, "launch and wait & job", err)
	if outcome := decodeOutcome(t, out); outcome.Status != 3 || len(shown.ShownEnds) != 1 {
		t.Fatalf("wait status = %d with shown ends %v, want the job's exit: %s", outcome.Status, shown.ShownEnds, out)
	}

	f = newProgramFixture(t)
	started := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = started }
	_, err = f.call(t, t.Context(), "sleep 30 &")
	testutil.FailErr(t, "launch & job", err)
	handle := onlyLedgerJob(t, f)
	reader := &command.CommandOutputTool{Registry: f.Background}
	read := func() []string {
		t.Helper()
		result := &tools.ToolInvocationOut{}
		_, err := reader.Run(t.Context(), map[string]any{"handle": handle}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: f.Session}, Effects: tools.InvocationEffects{Out: result},
		})
		testutil.FailErr(t, "read job output", err)
		var ids []string
		for _, end := range result.ShownEnds {
			ids = append(ids, end.SourceID)
		}
		return ids
	}
	if running := read(); len(running) != 0 || len(started.ShownEnds) != 0 {
		t.Fatalf("a running job was shown as ended: %v, %v", started.ShownEnds, running)
	}
	_, err = f.Background.Lifecycle.Stop(f.Session, handle, bgprocess.TerminationStoppedByUser)
	testutil.FailErr(t, "stop job", err)
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, handle)
	testutil.FailErr(t, "wait for & job", err)
	if ended := read(); !slices.Equal(ended, []string{handle}) {
		t.Fatalf("shown ends = %v, want %s", ended, handle)
	}
}

// Of several jobs that ended, wait -n takes the one whose status it returns. The
// others stay for the next one.
func TestWaitForTheNextJobTakesOneJob(t *testing.T) {
	f := newProgramFixture(t)
	shown := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = shown }
	jobs, left := f.Runtime.Supervisor.Jobs(f.Session, "default"), map[string]int{}
	const launch = "external -- /bin/sh -c 'until test -e go; do sleep 0.02; done; exit %d' &\n"
	_, err := f.call(t, t.Context(), fmt.Sprintf(launch+launch+launch+launch, 1, 2, 3, 4))
	testutil.FailErr(t, "launch & jobs", err)
	for i := range 4 {
		handle, err := jobs.Resolve(fmt.Sprintf("%%%d", i+1))
		testutil.FailErr(t, "resolve the job", err)
		left[handle] = i + 1
	}
	testutil.FailErr(t, "let the jobs end", os.WriteFile(filepath.Join(f.Dir, "go"), nil, 0o600))
	for handle := range left {
		_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, handle)
		testutil.FailErr(t, "wait for the job to end", err)
	}
	for len(left) > 0 {
		waiting := "wait -n " + strings.Join(slices.Sorted(maps.Keys(left)), " ")
		shown.TakeShownEnds()
		out, err := f.call(t, t.Context(), waiting)
		testutil.FailErr(t, waiting, err)
		ends := shown.TakeShownEnds()
		if len(ends) != 1 || left[ends[0].SourceID] != decodeOutcome(t, out).Status {
			t.Fatalf("%s shows %v of %v: %s", waiting, ends, left, out)
		}
		delete(left, ends[0].SourceID)
	}
}

// A command that cut its own output shows neither a job's end nor a subscription's
// fire, so both stay owed.
func TestACommandThatCutItsOutputShowsNothingOwed(t *testing.T) {
	f := newProgramFixture(t)
	released := 0
	f.Runtime.WatchBuiltins = func(tc tools.ToolContext) watchcommand.Port {
		return &firedPort{out: tc.Effects.Out, fire: tools.ShownFire{ID: "fire", Release: func() { released++ }}}
	}
	call := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = call }
	out, err := f.call(t, t.Context(), "external -- /bin/sh -c 'exit 3' &\nwait $!\nwait '$db/records.db' 'SELECT 1'\nexternal -- /bin/sh -c 'yes line | head -n 200000'")
	testutil.FailErr(t, "wait, then print more than fits", err)
	if outcome := decodeOutcome(t, out); !outcome.Truncated || len(call.ShownEnds) != 0 || len(call.ShownFires) != 0 || released != 1 {
		t.Fatalf("cut output: %t, shown ends %v, fires %d, released %d; want cut output that shows none and frees the fire",
			outcome.Truncated, call.ShownEnds, len(call.ShownFires), released)
	}
}

// A command that fails without a result shows no job's end, so the end stays owed.
func TestACommandWithoutAResultShowsNoJobsEnd(t *testing.T) {
	f := newProgramFixture(t)
	f.Runtime.Evaluate = func(ctx context.Context, plan commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		outcome, err := commandprogram.Evaluate(ctx, plan, ports)
		return outcome, errors.Join(err, &commandprogram.ResultNotRecorded{Cause: errors.New("the receipt could not be stored")})
	}
	call := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = call }
	out, err := f.call(t, t.Context(), "external -- /bin/sh -c 'exit 3' &\nwait $!")
	if err == nil || out != "" {
		t.Fatalf("the command returned %q, %v; want no result", out, err)
	}
	if len(call.ShownEnds) != 0 {
		t.Fatalf("a call without a result shows %v", call.ShownEnds)
	}
}

// What a job waits for is shown by the job's own output, not by the result of
// the command that started it.
func TestACommandDoesNotShowTheEndsItsJobWaitedFor(t *testing.T) {
	f := newProgramFixture(t)
	call := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = call }
	_, err := f.call(t, t.Context(), "external -- /bin/sh -c 'exit 3' &")
	testutil.FailErr(t, "launch the first job", err)
	first := onlyLedgerJob(t, f)
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, first)
	testutil.FailErr(t, "wait for the first job", err)
	out, err := f.call(t, t.Context(), "wait "+first+" &\nwait $!")
	testutil.FailErr(t, "wait in a job", err)
	if outcome := decodeOutcome(t, out); outcome.Status != 3 {
		t.Fatalf("the waiting job ended with %d, want the first job's status: %s", outcome.Status, out)
	}
	if len(call.ShownEnds) != 1 || call.ShownEnds[0].SourceID == first {
		t.Fatalf("the command shows %v, want only the end of the job it waited for, not %s", call.ShownEnds, first)
	}
}

// A command that parks says with its own result, not with the parked call's,
// which jobs' ends it shows, also of a job that ended before the command parked.
func TestAParkedCommandsResultNamesTheJobEndsItShows(t *testing.T) {
	f := newProgramFixture(t)
	clock, parking := programtest.NewManualClock(), newRecordingParking()
	f.Runtime.Clock, f.Runtime.Parking = clock, parking
	var call *tools.ToolInvocationOut
	f.Configure = func(tc *tools.ToolContext) {
		call = &tools.ToolInvocationOut{}
		tc.Effects.Out = call
	}
	_, err := f.call(t, t.Context(), "external -- /bin/sh -c 'until test -e go; do sleep 0.02; done; exit 3' &")
	testutil.FailErr(t, "launch & job", err)
	running := onlyLedgerJob(t, f)
	_, err = f.call(t, t.Context(), "external -- /bin/sh -c 'exit 0' &")
	testutil.FailErr(t, "launch the short & job", err)
	jobs := f.Runtime.Supervisor.Jobs(f.Session, "default")
	ended, err := jobs.Resolve("%2")
	testutil.FailErr(t, "resolve the short job", err)
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, ended)
	testutil.FailErr(t, "wait for the short job", err)
	done := make(chan callResult, 1)
	go func() {
		// A finished job's %N is released when the next command starts.
		content, err := f.call(t, t.Context(), "wait "+ended+"; wait %1")
		done <- callResult{content, err}
	}()
	testutil.WaitFor(t, "the wait can park", func() bool {
		return len(done) > 0 || slices.Contains(clock.TimersDue(), toolcontract.ProgramParkThreshold)
	})
	if len(done) > 0 {
		early := <-done
		t.Fatalf("the wait ended before it could park: %s, %v", early.content, early.err)
	}
	clock.Advance(toolcontract.ProgramParkThreshold)
	testutil.FailErr(t, "park the wait", (<-done).err)
	if ends := call.ShownEnds; len(ends) != 0 {
		t.Fatalf("the parked call shows %v, which its command's result shows", ends)
	}
	parked := <-parking.parked
	testutil.FailErr(t, "let the job end", os.WriteFile(filepath.Join(f.Dir, "go"), nil, 0o600))
	settled := <-parked.settled
	testutil.FailErr(t, "settle the parked wait", settled.err)
	if outcome := decodeOutcome(t, settled.result); outcome.Status != 3 ||
		!slices.Equal(settled.shown, []api.ShownEnd{owedresults.KindProcess.End(ended), owedresults.KindProcess.End(running)}) {
		t.Fatalf("the wait ended with status %d and shows %v, want the ends of %s and %s", outcome.Status, settled.shown, ended, running)
	}
}

// firedPort has a fire for every query at once.
type firedPort struct {
	watchcommand.Port
	out  *tools.ToolInvocationOut
	fire tools.ShownFire
}

func (*firedPort) HasRecordsDB(context.Context) bool { return true }

func (p *firedPort) WaitQuery(context.Context, queryengine.ParsedBuiltin, *commandprogram.ExecutionWait, time.Duration, watchcommand.Unknown) (watchcommand.WaitResult, *sqlshape.Refusal, error) {
	p.out.AddShownFire(p.fire)
	return watchcommand.WaitResult{Output: "fired\n"}, nil, nil
}

// A fire that a program printed before it left its call closes with the message
// that shows the program's output: its own result, or the end of the job that it
// goes on as.
func TestAFireOfAProgramThatLeavesItsCallGoesWithItsOutput(t *testing.T) {
	for _, parks := range []bool{true, false} {
		t.Run(map[bool]string{true: "it parks", false: "it goes on as a job"}[parks], func(t *testing.T) {
			f := newProgramFixture(t)
			clock, parking := programtest.NewManualClock(), newRecordingParking()
			parking.unavailable = !parks
			f.Runtime.Clock, f.Runtime.Parking = clock, parking
			left, released := make(chan string, 1), make(chan struct{}, 1)
			f.Runtime.WatchBuiltins = func(tc tools.ToolContext) watchcommand.Port {
				return &firedPort{out: tc.Effects.Out, fire: tools.ShownFire{ID: "fire",
					Release:      func() { released <- struct{}{} },
					LeaveWithJob: func(_ context.Context, handle string) error { left <- handle; return nil },
				}}
			}
			var call *tools.ToolInvocationOut
			f.Configure = func(tc *tools.ToolContext) {
				call = &tools.ToolInvocationOut{}
				tc.Effects.Out = call
			}
			_, err := f.call(t, t.Context(), "external -- /bin/sh -c 'until test -e go; do sleep 0.02; done' &")
			testutil.FailErr(t, "launch & job", err)
			done := make(chan callResult, 1)
			go func() {
				content, err := f.call(t, t.Context(), "wait '$db/records.db' 'SELECT 1'; wait %1")
				done <- callResult{content, err}
			}()
			testutil.WaitFor(t, "the program waits for the job", func() bool { return clock.Pending() >= 2 })
			clock.Advance(toolcontract.ProgramInlineWait)
			returned := testutil.Receive(t, "the call returns", done)
			testutil.FailErr(t, "leave the call", returned.err)
			if len(call.ShownFires) != 0 {
				t.Fatalf("the call shows %v, which only the program's output holds", call.ShownFires)
			}
			testutil.FailErr(t, "let the job end", os.WriteFile(filepath.Join(f.Dir, "go"), nil, 0o600))
			if parks {
				parked := testutil.Receive(t, "the program parks", parking.parked)
				settled := testutil.Receive(t, "the program settles", parked.settled)
				testutil.FailErr(t, "settle the program", settled.err)
				if !slices.Contains(settled.shown, owedresults.KindWatchFire.End("fire")) {
					t.Fatalf("the program's result shows %v", settled.shown)
				}
				select {
				case <-released:
					t.Fatal("another wait may take the fire before the program's message is stored")
				default:
				}
				parked.tell()
			} else {
				var running command.RunningProgramResult
				testutil.FailErr(t, "decode the running program", json.Unmarshal([]byte(returned.content), &running))
				if handle := testutil.Receive(t, "the fire goes with the job", left); handle == "" || handle != running.Handle {
					t.Fatalf("the fire goes with job %q, want %q", handle, running.Handle)
				}
			}
			testutil.Receive(t, "the fire is released", released)
		})
	}
}
