//go:build unix

package toolhost

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

type waitStateParking struct{ parked chan *waitStatePark }
type waitStatePark struct {
	request tools.ProgramPark
	settled chan string
}

func (p waitStateParking) ParkProgram(_ context.Context, _ tools.ToolContext, request tools.ProgramPark) (tools.ParkedProgram, error) {
	if request.Claim == nil || !request.Claim() {
		return nil, tools.ErrWaitEnded
	}
	parked := &waitStatePark{request: request, settled: make(chan string, 1)}
	p.parked <- parked
	return parked, nil
}
func (p *waitStatePark) Promote(context.Context, func() (tools.PromotedProgram, error)) error {
	return tools.ErrWaitEnded
}

func (p *waitStatePark) LeaseID() string                                   { return "fixture-wait" }
func (p *waitStatePark) KeepResume(context.Context, json.RawMessage) error { return nil }

func (p *waitStatePark) HoldUntilTold(func()) {}

func (p *waitStatePark) Settle(_ context.Context, result string, _ []api.ShownEnd, _ error) {
	p.settled <- result
}

type observedProgramWaits struct {
	port   commandprogram.ProgramWaits
	states chan commandprogram.WaitState
}

func (o observedProgramWaits) Block(ctx context.Context, state commandprogram.WaitState) (func(), error) {
	o.states <- state
	return o.port.Block(ctx, state)
}

type waitStateFixture struct {
	*pathsFixture
	clock  *programtest.ManualClock
	parked chan *waitStatePark
	states chan commandprogram.WaitState
}

func newWaitStateFixture(t *testing.T) *waitStateFixture {
	t.Helper()
	f := &waitStateFixture{pathsFixture: newPathsFixture(t), clock: programtest.NewManualClock(), parked: make(chan *waitStatePark, 4), states: make(chan commandprogram.WaitState, 64)}
	f.Runtime.Clock = f.clock
	f.Runtime.Parking = waitStateParking{parked: f.parked}
	f.Runtime.Evaluate = func(ctx context.Context, plan commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		ports.Waits = observedProgramWaits{port: ports.Waits, states: f.states}
		return commandprogram.Evaluate(ctx, plan, ports)
	}
	return f
}
func decodeWaitOutcome(t *testing.T, content string) command.ProgramOutcome {
	t.Helper()
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode program outcome", json.Unmarshal([]byte(content), &outcome))
	return outcome
}
func (f *waitStateFixture) call(t *testing.T, source string) string {
	t.Helper()
	content, err := f.Call(t, t.Context(), source)
	testutil.FailErr(t, "run waiting program", err)
	return content
}
func (f *waitStateFixture) start(t *testing.T, source string) <-chan string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan string, 1)
	t.Cleanup(func() {
		cancel()
		f.until(t, "the program to stop after its context ended", func() bool {
			select {
			case <-done:
				return true
			default:
				return false
			}
		})
	})
	go func() {
		defer close(done)
		content, err := f.Call(t, ctx, source)
		if err != nil {
			t.Errorf("run waiting program: %v", err)
			return
		}
		done <- content
	}()
	return done
}

// waitYields bounds a wait in scheduler yields, so a lost wake fails the test that
// lost it instead of the package timeout. Nothing here reads a wall clock.
const waitYields = 1 << 28

func (f *waitStateFixture) until(t *testing.T, what string, ready func() bool) {
	t.Helper()
	for range waitYields {
		if ready() {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("stuck waiting for %s; pending timers %v", what, f.clock.TimersDue())
}

// awaitTimers waits until the program has registered these exact timers.
func (f *waitStateFixture) awaitTimers(t *testing.T, durations ...time.Duration) {
	t.Helper()
	for _, d := range durations {
		f.until(t, "a timer due in "+d.String(), func() bool { return slices.Contains(f.clock.TimersDue(), d) })
	}
}

func receive[T any](t *testing.T, f *waitStateFixture, values <-chan T, what string) T {
	t.Helper()
	var value T
	f.until(t, what, func() bool {
		select {
		case value = <-values:
			return true
		default:
			return false
		}
	})
	return value
}

func TestCommandEntryOutputSubstitutionWaitsAndPreservesBytes(t *testing.T) {
	for _, tc := range []struct{ name, source, output string }{
		{"writer backpressure", "printf x > >(sleep 120; cat)", "x"},
		{"completion join", "true > >(sleep 120; printf done)", "done"},
		{"ordinary completion", "printf input > >(cat)", "input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWaitStateFixture(t)
			done := f.start(t, tc.source)
			var content string
			if tc.name == "ordinary completion" {
				content = <-done
			} else {
				pending := <-f.parked
				<-done
				f.clock.Advance(119 * time.Second)
				select {
				case early := <-pending.settled:
					t.Fatalf("substitution ended early: %s", early)
				default:
				}
				f.clock.Advance(time.Second)
				content = <-pending.settled
			}
			outcome := decodeWaitOutcome(t, content)
			if outcome.State != "completed" || outcome.Status != 0 || outcome.Stdout != tc.output {
				t.Fatalf("substitution %+v", outcome)
			}
		})
	}
}

func TestCommandEntryTimedReadPreservesPartialInputAndInheritedDescriptor(t *testing.T) {
	f := newWaitStateFixture(t)
	done := f.start(t, `{ printf part; sleep 120; printf '\nnext\n'; } | { read -t 5 first; status=$?; read second; read third; printf '%s:%s:%s:%s\n' "$status" "$first" "$second" "$third"; }`)
	var state commandprogram.WaitState
	for state.Statement != "read -t 5 first" {
		state = receive(t, f, f.states, "a wait state")
	}
	f.awaitTimers(t, 120*time.Second, 5*time.Second)
	f.clock.Advance(5 * time.Second)
	pending := receive(t, f, f.parked, "the program to park")
	receive(t, f, done, "the call's result")
	f.clock.Advance(115 * time.Second)
	outcome := decodeWaitOutcome(t, receive(t, f, pending.settled, "the parked program's result"))
	if outcome.State != "completed" || outcome.Status != 0 || outcome.Stdout != "142:part::next\n" {
		t.Fatalf("read reuse %+v", outcome)
	}
}
func TestCommandEntryTimedReadValidatesAndPollsWithoutConsuming(t *testing.T) {
	for _, tc := range []struct {
		program, stdout, stderr string
		status                  int
	}{
		{`read -t invalid value`, "", "read: invalid: invalid timeout specification\n", 1},
		{`value=kept; read -t 0 value <<< ready; printf '%s:%s\n' "$?" "$value"`, "0:kept\n", "", 0},
		{`value=kept; read -t 0 value; printf '%s:%s\n' "$?" "$value"`, "0:kept\n", "", 0},
	} {
		t.Run(tc.program, func(t *testing.T) {
			f := newWaitStateFixture(t)
			outcome := decodeWaitOutcome(t, f.call(t, tc.program))
			if outcome.Status != tc.status || outcome.Stdout != tc.stdout || outcome.Stderr != tc.stderr || outcome.Refusal != nil {
				t.Fatalf("read %+v", outcome)
			}
		})
	}
}
func TestCommandEntryPollingLoopRunsProbesBetweenFullSleeps(t *testing.T) {
	f := newWaitStateFixture(t)
	started := f.clock.Now()
	done := f.start(t, `{ sleep 12; touch ready; } & until test -f ready; do sleep 5; done; echo done`)
	waitUntil := func(until time.Time) {
		f.until(t, "the wait until "+until.String(), func() bool {
			select {
			case state := <-f.states:
				return state.Until.Equal(until)
			case result := <-done:
				t.Fatalf("program ended before wait %s: %s", until, result)
			default:
			}
			return false
		})
	}
	for step := 1; step <= 2; step++ {
		waitUntil(started.Add(time.Duration(step) * 5 * time.Second))
		f.clock.Advance(5 * time.Second)
	}
	waitUntil(started.Add(12 * time.Second))
	f.clock.Advance(2 * time.Second)
	waitUntil(started.Add(15 * time.Second))
	select {
	case result := <-done:
		t.Fatalf("readiness woke sleep early: %s", result)
	case parked := <-f.parked:
		t.Fatalf("short polling interval parked: %+v", parked.request)
	default:
	}
	f.clock.Advance(3 * time.Second)
	outcome := decodeWaitOutcome(t, receive(t, f, done, "the call's result"))
	if outcome.State != "completed" || outcome.Status != 0 || outcome.Stdout != "done\n" {
		t.Fatalf("readiness loop %+v", outcome)
	}
}

func TestCommandWaitingCatalogGoldenPrograms(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "command catalog", err)
	var contract struct {
		Golden []struct {
			ID, Program string
			Expected    struct {
				Stdout, Stderr string
				Status         int
			}
		} `json:"golden_programs"`
	}
	testutil.FailErr(t, "decode waiting goldens", json.Unmarshal(catalog.Contracts["golden"], &contract))
	for _, golden := range contract.Golden {
		if golden.ID != "read-timer-zero-ready" && golden.ID != "read-timer-invalid" {
			continue
		}
		t.Run(golden.ID, func(t *testing.T) {
			f := newWaitStateFixture(t)
			got := decodeWaitOutcome(t, f.call(t, golden.Program))
			want := golden.Expected
			if got.Status != want.Status || got.Stdout != want.Stdout || got.Stderr != want.Stderr || got.Refusal != nil {
				t.Fatalf("golden result %+v", got)
			}
		})
	}
}

func TestCommandEntryParallelXargsTracksEachLiveActivity(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		completed   int
	}{
		{"all children waiting", "120\n120\n", 0},
		{"second child runnable", "120\n0\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWaitStateFixture(t)
			program := "printf '" + strings.ReplaceAll(tc.input, "\n", `\n`) + "' | xargs -n1 -P2 sleep; echo done"
			f.call(t, program)
			pending := receive(t, f, f.parked, "the program to park")
			completed := 0
			for operation, states := range f.Executions(t) {
				if strings.Contains(operation, "sleep") {
					completed += strings.Count(states, "completed;")
				}
			}
			if completed != tc.completed {
				t.Fatalf("completed sleep children %d, want %d", completed, tc.completed)
			}
			f.clock.Advance(120 * time.Second)
			outcome := decodeWaitOutcome(t, receive(t, f, pending.settled, "the parked program's result"))
			if outcome.Status != 0 || outcome.State != "completed" || outcome.Stdout != "done\n" {
				t.Fatalf("parallel wait %+v", outcome)
			}
		})
	}
}

func TestCommandEntryCompletedOrEmptyWaitStaysInlinePastTheThreshold(t *testing.T) {
	for _, source := range []string{"sleep 0.2; wait", "true & sleep 0.2; wait %1"} {
		t.Run(source, func(t *testing.T) {
			f := newWaitStateFixture(t)
			done := f.start(t, source)
			f.awaitTimers(t, 200*time.Millisecond)
			f.until(t, "every job to finish", func() bool { return len(f.Background.ActiveJobs(f.Session)) == 0 })
			f.clock.Advance(20 * time.Second)
			outcome := decodeWaitOutcome(t, receive(t, f, done, "the call's result"))
			if outcome.Status != 0 {
				t.Fatalf("inline wait %+v", outcome)
			}
			select {
			case parked := <-f.parked:
				t.Fatalf("ready wait parked %+v", parked.request)
			default:
			}
		})
	}
}

func TestCommandWaitingExternalHelper(t *testing.T) {
	if os.Getenv("PW_COMMAND_WAIT_HELPER") != "1" {
		return
	}
	// The lock is free again only when this process is gone.
	alive, err := os.OpenFile("external-alive", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil || syscall.Flock(int(alive.Fd()), syscall.LOCK_EX) != nil {
		os.Exit(2)
	}
	if err := os.WriteFile("running", []byte("ready"), 0o600); err != nil {
		os.Exit(2)
	}
	for {
		if _, err := os.Stat("release"); err == nil {
			break
		}
		runtime.Gosched()
	}
	fmt.Print("external done\n")
	runtime.KeepAlive(alive)
	os.Exit(7)
}
func (f *waitStateFixture) externalHelper() string {
	return "PW_COMMAND_WAIT_HELPER=1 external -- " + strconv.Quote(f.helper) + " '-test.run=^TestCommandWaitingExternalHelper$'"
}
func (f *waitStateFixture) awaitExternal(t *testing.T) {
	t.Helper()
	f.until(t, "the external helper to start", func() bool {
		_, err := os.Stat(filepath.Join(f.Dir, "running"))
		return err == nil
	})
}
func TestCommandEntryOrdinaryExternalRemainsRunnableBesideBackgroundSleep(t *testing.T) {
	f := newWaitStateFixture(t)
	done := f.start(t, "sleep 120 & "+f.externalHelper())
	f.awaitExternal(t)
	f.awaitTimers(t, 120*time.Second)
	f.clock.Advance(20 * time.Second)
	select {
	case parked := <-f.parked:
		t.Fatalf("running external process parked %+v", parked.request)
	default:
	}
	testutil.FailErr(t, "release external fixture", os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0o600))
	outcome := decodeWaitOutcome(t, receive(t, f, done, "the call's result"))
	if outcome.Status != 7 || outcome.Stdout != "external done\n" {
		t.Fatalf("external result %+v", outcome)
	}
	f.clock.Advance(100 * time.Second)
}
func TestCommandEntryExactExternalJobWaitParksAndResumes(t *testing.T) {
	f := newWaitStateFixture(t)
	done := f.start(t, f.externalHelper()+" & wait $!")
	f.awaitExternal(t)
	f.awaitTimers(t, toolcontract.ProgramParkThreshold)
	f.clock.Advance(10 * time.Second)
	pending := receive(t, f, f.parked, "the program to park")
	if got := receive(t, f, done, "the call's result"); !strings.Contains(got, "parked") {
		t.Fatalf("job wait result %s", got)
	}
	testutil.FailErr(t, "complete external job", os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0o600))
	outcome := decodeWaitOutcome(t, receive(t, f, pending.settled, "the parked program's result"))
	if outcome.Status != 7 || outcome.State != "completed" {
		t.Fatalf("external job %+v", outcome)
	}
}
func TestCommandEntryExternalTimeoutParksAndReapsTheChild(t *testing.T) {
	f := newWaitStateFixture(t)
	done := f.start(t, strings.Replace(f.externalHelper(), " external -- ", " timeout 60 external -- ", 1))
	f.awaitExternal(t)
	pending := receive(t, f, f.parked, "the program to park")
	receive(t, f, done, "the call's result")
	f.clock.Advance(60 * time.Second)
	outcome := decodeWaitOutcome(t, receive(t, f, pending.settled, "the parked program's result"))
	if outcome.Status != 124 || outcome.State != "completed" {
		t.Fatalf("external timeout %+v", outcome)
	}
	if !aliveLockFree(t, f.Dir, "external-alive") {
		t.Fatal("the program settled while its timed out child still ran")
	}
}

func TestCommandEntryAwaitedBackgroundFramesKeepTheExactJobIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"pipeline", "HELPER | cat", 7},
		{"process substitution", "cat <(HELPER)", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWaitStateFixture(t)
			body := strings.ReplaceAll(tc.body, "HELPER", f.externalHelper())
			done := f.start(t, "{ "+body+"; } & wait $!")
			f.awaitExternal(t)
			f.awaitTimers(t, toolcontract.ProgramParkThreshold)
			f.clock.Advance(10 * time.Second)
			pending := receive(t, f, f.parked, "the program to park")
			receive(t, f, done, "the call's result")
			testutil.FailErr(t, "release background external fixture", os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0o600))
			outcome := decodeWaitOutcome(t, receive(t, f, pending.settled, "the parked program's result"))
			if outcome.State != "completed" || outcome.Status != tc.status {
				t.Fatalf("background frame %+v", outcome)
			}
		})
	}
}

// A program that outlives its foreground budget becomes a supervised handle. Its own
// later bare wait has no job to wait for, and must not trip over that handle.
func TestCommandEntryBareWaitIgnoresItsOwnContinuation(t *testing.T) {
	f := newWaitStateFixture(t)
	done := f.start(t, f.externalHelper()+"; wait; echo after")
	f.awaitExternal(t)
	f.awaitTimers(t, toolcontract.ProgramInlineWait)
	f.clock.Advance(toolcontract.ProgramInlineWait)
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode running program", json.Unmarshal([]byte(receive(t, f, done, "the call's result")), &running))
	if running.State != "running" || running.Handle == "" {
		t.Fatalf("result %+v", running)
	}
	testutil.FailErr(t, "complete external fixture", os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0o600))
	status, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
	testutil.FailErr(t, "join continuation", err)
	if status != 0 {
		snapshot, snapErr := f.Background.Snapshot(t.Context(), f.Session, running.Handle, 4096)
		t.Fatalf("status %d; output %q (%v)", status, snapshot.Output, snapErr)
	}
}

// Stopping a program's running handle ends the & jobs it started: an external
// child started with & is gone, and the stop reports the jobs it ended.
func TestCommandEntryStopEndsTheProgramsBackgroundJobs(t *testing.T) {
	f := newWaitStateFixture(t)
	done := f.start(t, backgroundJobHelper(f)+" & "+f.externalHelper())
	f.until(t, "the background child to start", func() bool {
		_, err := os.Stat(filepath.Join(f.Dir, "job-running"))
		return err == nil
	})
	f.awaitExternal(t)
	if aliveLockFree(t, f.Dir, "alive") {
		t.Fatal("the background child released its lock while running")
	}
	jobs := f.Background.ActiveJobs(f.Session)
	if len(jobs) != 1 {
		t.Fatalf("background jobs %+v", jobs)
	}
	f.awaitTimers(t, toolcontract.ProgramInlineWait)
	f.clock.Advance(toolcontract.ProgramInlineWait)
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode running program", json.Unmarshal([]byte(receive(t, f, done, "the call's result")), &running))
	if running.State != "running" || running.Handle == "" {
		t.Fatalf("result %+v", running)
	}
	defer func() { _ = os.WriteFile(filepath.Join(f.Dir, "release"), nil, 0o600) }()
	_, err := f.Background.Lifecycle.Stop(f.Session, running.Handle, bgprocess.TerminationStoppedByAgent)
	testutil.FailErr(t, "stop the program", err)
	var snapshot bgprocess.Snapshot
	f.until(t, "the background child and its job to end with the program", func() bool {
		var err error
		snapshot, err = f.Background.Snapshot(t.Context(), f.Session, jobs[0].Handle, 0)
		testutil.FailErr(t, "snapshot background job", err)
		return snapshot.HasExit && aliveLockFree(t, f.Dir, "alive")
	})
	if snapshot.TerminationReason != bgprocess.TerminationStoppedByAgent {
		t.Fatalf("background job ended as %q, not by the program's stop", snapshot.TerminationReason)
	}
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
	testutil.FailErr(t, "join the stopped program", err)
	output, err := f.Background.Output.ReadCommandOutput(t.Context(), f.Session, running.Handle, 0)
	testutil.FailErr(t, "read the stopped program's result", err)
	if output.ProgramStopCode != policycode.ToolOwnerInterrupted.String() || output.TerminationReason != bgprocess.TerminationStoppedByAgent {
		t.Fatalf("stopped program %+v", output)
	}
}

func backgroundJobHelper(f *waitStateFixture) string {
	return "PW_COMMAND_JOB_HELPER=1 external -- " + strconv.Quote(f.helper) + " '-test.run=^TestCommandBackgroundJobHelper$'"
}

// TestCommandBackgroundJobHelper holds a lock on "alive" for as long as its
// process lives, so the test sees the process end even across namespaces.
func TestCommandBackgroundJobHelper(t *testing.T) {
	if os.Getenv("PW_COMMAND_JOB_HELPER") != "1" {
		return
	}
	alive, err := os.OpenFile("alive", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil || syscall.Flock(int(alive.Fd()), syscall.LOCK_EX) != nil {
		os.Exit(2)
	}
	if err := os.WriteFile("job-running", nil, 0o600); err != nil {
		os.Exit(2)
	}
	for {
		time.Sleep(time.Hour)
	}
}

// aliveLockFree reports whether no live process holds the helper's lock.
func aliveLockFree(t *testing.T, dir, name string) bool {
	t.Helper()
	alive, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR, 0o600)
	testutil.FailErr(t, "open helper lock", err)
	defer alive.Close()
	if syscall.Flock(int(alive.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return false
	}
	_ = syscall.Flock(int(alive.Fd()), syscall.LOCK_UN)
	return true
}

// A command that outlives its call still says what its searches left out: with
// the handle when it goes on as a job, and with its result when it was parked.
func TestALongCommandSaysWhatItsSearchesLeftOut(t *testing.T) {
	leaving := func(t *testing.T) (*waitStateFixture, *tools.ToolInvocationOut) {
		t.Helper()
		f := newWaitStateFixture(t)
		held := filepath.Join(f.Dir, "held")
		testutil.FailErr(t, "create the covered folder", os.Mkdir(held, 0o755))
		for _, path := range []string{filepath.Join(held, "one.txt"), filepath.Join(f.Dir, "beside.txt")} {
			testutil.FailErr(t, "write fixture", os.WriteFile(path, []byte("canary\n"), 0o600))
		}
		policy := filepath.Join(t.TempDir(), "approvals.yaml")
		testutil.FailErr(t, "write the rule", os.WriteFile(policy, []byte("rules:\n  - {category: path, pattern: 'held/**', effect: ask}\n"), 0o600))
		store, err := settings.NewApprovalStoreAt(policy)
		testutil.FailErr(t, "read the rule", err)
		f.Runtime.Executor.Approvals.SetCheckpointManager(t.Context(), nil, settings.NewRuleApprovalGate(store, settingstest.EmptySources()))
		t.Cleanup(func() {
			testutil.FailErr(t, "release approval resolver", f.Runtime.Executor.Approvals.ReleaseEgressResolver(context.WithoutCancel(t.Context())))
		})
		out := &tools.ToolInvocationOut{}
		f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
		return f, out
	}
	t.Run("continued", func(t *testing.T) {
		f, out := leaving(t)
		done := f.start(t, "grep -r canary .; sleep 600")
		f.awaitTimers(t, toolcontract.ProgramInlineWait, 600*time.Second)
		f.clock.Advance(toolcontract.ProgramInlineWait)
		result := receive(t, f, done, "the call's result")
		if !out.Facts.HasCode(policycode.FilesLeftOut) {
			t.Fatalf("does not say that something was left out: %s", result)
		}
	})
	t.Run("parked", func(t *testing.T) {
		f, _ := leaving(t)
		delivered := make(chan guidance.ToolResultFacts, 1)
		f.Runtime.PostTool = func(_ context.Context, _ *api.Session, _ string, _ map[string]any, content string, _ int, facts guidance.ToolResultFacts) string {
			delivered <- facts
			return content
		}
		done := f.start(t, "{ sleep 20; grep -r canary .; } & wait $!")
		pending := receive(t, f, f.parked, "the program to park")
		receive(t, f, done, "the call's result")
		f.awaitTimers(t, 20*time.Second)
		f.clock.Advance(20 * time.Second)
		result := receive(t, f, pending.settled, "the parked program's result")
		if facts := receive(t, f, delivered, "the result's facts"); !facts.HasCode(policycode.FilesLeftOut) {
			t.Fatalf("does not say that something was left out: %s", result)
		}
	})
}
