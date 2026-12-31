//go:build !race

package loopwake_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// waitKind is one thing a session can wait on.
type waitKind struct {
	// chatOnly marks what only a coordinator waits on.
	chatOnly bool
	// probed marks a wait whose condition the engine asks for itself.
	probed bool
	arm    func(t *testing.T, f *endingFixture) string
	// happens is the event that satisfies the wait, once it is armed.
	happens func(t *testing.T, f *endingFixture)
}

// takenUp stores a wait and starts the engine on it, as after a restart.
func takenUp(conditions func(t *testing.T, f *endingFixture) awaitstore.Lease) func(*testing.T, *endingFixture) string {
	return func(t *testing.T, f *endingFixture) string {
		armed, err := f.waits.Arm(t.Context(), conditions(t, f))
		testutil.FailErr(t, "arm the wait", err)
		f.parkJob()
		return armed.ID
	}
}

func onCondition(condition awaitstore.Condition) func(*testing.T, *endingFixture) string {
	return takenUp(func(_ *testing.T, f *endingFixture) awaitstore.Lease { return f.lease(condition) })
}

func waitKinds() map[loopwake.WaitTrigger]waitKind {
	aWorkerWorks := func(arm func(*testing.T, *endingFixture) string) func(*testing.T, *endingFixture) string {
		return func(t *testing.T, f *endingFixture) string {
			f.workers.Workers = []workeroutcomes.WorkerReading{{
				Key:   workeroutcomes.WorkerRoundKey{WorkerID: "worker-1", WorkerName: "builder", Ordinal: 1, JobID: "job-1"},
				State: api.WorkerStateWorking, JobStatus: api.WorkerStatusRunning,
			}}
			return arm(t, f)
		}
	}
	aWorkerFinishes := func(t *testing.T, f *endingFixture) {
		round := &f.workers.Workers[0]
		round.State, round.JobStatus = api.WorkerStateDelivered, api.WorkerStatusComplete
		round.DeliveryOutstanding = true
		f.workers.PendingDeliveryJobs = []string{round.Key.JobID}
		f.finish(anchor.WorkerTaskFinished, "job-1")
		f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), endingSession, "job-1")
	}
	return map[loopwake.WaitTrigger]waitKind{
		loopwake.WaitTriggerTimer: {arm: onCondition(awaitstore.Condition{Kind: string(loopwake.WaitTriggerTimer)}), happens: deadlinePasses},
		loopwake.WaitTriggerNextWorkerDone: {
			chatOnly: true, happens: aWorkerFinishes,
			arm: aWorkerWorks(onCondition(awaitstore.Condition{Kind: string(loopwake.WaitTriggerNextWorkerDone), Handles: []string{"builder"}})),
		},
		loopwake.WaitTriggerAllWorkersIdle: {
			chatOnly: true, happens: aWorkerFinishes,
			arm: aWorkerWorks(onCondition(awaitstore.Condition{Kind: string(loopwake.WaitTriggerAllWorkersIdle)})),
		},
		loopwake.WaitTriggerOverlayPromote: {
			chatOnly: true,
			arm:      aWorkerWorks(onCondition(awaitstore.Condition{Kind: string(loopwake.WaitTriggerOverlayPromote)})),
			happens: func(t *testing.T, f *endingFixture) {
				f.overlayDue = true
				aWorkerFinishes(t, f)
			},
		},
		loopwake.WaitTriggerScanDone: {
			chatOnly: true,
			arm:      onCondition(awaitstore.Condition{Kind: string(loopwake.WaitTriggerScanDone)}),
			happens: func(t *testing.T, f *endingFixture) {
				f.finish(anchor.ScanFinished, "scan-1")
			},
		},
		loopwake.WaitTriggerProcessDone: {
			arm: onCondition(awaitstore.Condition{Kind: string(loopwake.WaitTriggerProcessDone), Handles: []string{"command-1"}}),
			happens: func(t *testing.T, f *endingFixture) {
				f.commandDone = true
				f.loop.Subscriptions.RecordOrHold(t.Context(), watch.Happening{Key: "command-1", Session: endingSession, Record: func(ctx context.Context) error {
					_, err := f.loop.Nudges.EndProcessWait(ctx, endingSession, "command-1", anchor.Envelope{Subject: "command-1", CommandCompletionDigest: endingResult})
					return err
				}})
			},
		},
		loopwake.WaitTriggerWatchMatch: {arm: selectWatch, happens: func(t *testing.T, f *endingFixture) {
			fact := watch.ProcessCompletionFact{OccurrenceID: "run-1", Handle: "command-1", Outcome: awaitstore.OutcomeSatisfied, Report: endingResult}
			f.loop.Subscriptions.RecordOrHold(t.Context(), watch.Happening{Key: "command-1", Session: endingSession, Record: func(ctx context.Context) error {
				_, err := f.watches.RecordProcessDone(ctx, endingSession, fact)
				return err
			}})
		}},
		loopwake.WaitTriggerHTTPReady: {probed: true, arm: takenUp(func(t *testing.T, f *endingFixture) awaitstore.Lease {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
			t.Cleanup(server.Close)
			lease := f.lease(awaitstore.Condition{Kind: string(loopwake.WaitTriggerHTTPReady), URL: server.URL, Method: http.MethodGet, StatusMin: 200, StatusMax: 299})
			lease.LoopbackPorts = []uint16{uint16(server.Listener.Addr().(*net.TCPAddr).Port)}
			return lease
		})},
		loopwake.WaitTriggerPortReady: {probed: true, arm: takenUp(func(t *testing.T, f *endingFixture) awaitstore.Lease {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			testutil.FailErr(t, "listen", err)
			t.Cleanup(func() { _ = listener.Close() })
			port := uint16(listener.Addr().(*net.TCPAddr).Port)
			lease := f.lease(awaitstore.Condition{Kind: string(loopwake.WaitTriggerPortReady), Host: "localhost", Port: port})
			lease.LoopbackPorts = []uint16{port}
			return lease
		})},
		loopwake.WaitTriggerProgramDone: {arm: func(_ *testing.T, f *endingFixture) string {
			if !f.worker {
				f.runWorkflow()
			}
			f.program = f.park()
			return f.program.LeaseID()
		}, happens: func(t *testing.T, f *endingFixture) { f.program.Settle(t.Context(), endingResult, nil, nil) }},
	}
}

// runWorkflow gives the chat a running workflow, whose hold can put a deadline
// on a parked command. The wake of that deadline then has a turn.
func (f *endingFixture) runWorkflow() {
	run := &wokenHost{f: f, asked: map[string]bool{}}
	f.host = func(deps *loopwake.LoopDeps) {
		deps.WorkflowSource = &loopwake.WorkflowDomains{Runs: run, Approvals: run, Obligations: run}
		resume := deps.RunPrompt
		deps.RunPrompt = func(ctx context.Context, wake loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			if wake.ReceiptID != "" {
				return resume(ctx, wake)
			}
			return &promptresult.Result{}, loopwake.UnbegunTurn("", f.openTurn(nil))
		}
	}
	f.start()
}

// A parked command whose deadline passes is stopped and its turn has the result,
// also when the store could not say what the session waited on as the deadline was set.
func TestAParkedCommandsDeadlineStopsItWhenItsWaitWasUnread(t *testing.T) {
	for nth, name := range []string{"read", "unread"} {
		t.Run(name, func(t *testing.T) {
			f := newEndingFixture(t, false)
			f.runWorkflow()
			leaseID := f.park().LeaseID()
			f.faults.During("FROM wait_leases WHERE session_id", nth, func() {
				f.loop.Waits.EnterSleep(t.Context(), endingSession, time.Now(), "hold", []loopwake.WaitTrigger{loopwake.WaitTriggerTimer}, nil, loopwake.SleepMoverHost, loopwake.SleepHoldParkedProgram)
			})
			testutil.WaitFor(t, "the deadline to fire", func() bool { return f.visible.Load() == 0 })
			f.join()
			f.pass()
			f.pass()
			if status, _ := f.wait(leaseID); status != "interrupted" || f.stops != 1 || f.opened != 1 || f.chat[leaseID] != stoppedResult {
				t.Fatalf("the wait is %s after %d stops and %d results, the chat has %v", status, f.stops, f.opened, f.chat)
			}
		})
	}
}

func selectWatch(t *testing.T, f *endingFixture) string {
	lease := f.lease(awaitstore.Condition{Kind: string(loopwake.WaitTriggerWatchMatch)})
	owner := watch.ScopeOwner(testdbseed.DefaultProjectID, endingSession, lease.WorkerJobID)
	registered, err := f.watches.Register(t.Context(), watch.RegisterRequest{
		Owner: owner, InvocationID: "watch", Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}},
	})
	testutil.FailErr(t, "register the watch", err)
	lease.Conditions[0].Handles = []string{registered.Handle}
	selected, err := f.watches.SelectOrPark(t.Context(), watch.SelectRequest{Owner: owner, Handles: []string{registered.Handle}, AllowPark: true, ParkLease: lease})
	testutil.FailErr(t, "wait on the watch", err)
	f.parkJob()
	return selected.Lease.ID
}

// deadlinePasses ends whatever the session waits on by its deadline. A chat's
// is a timer of the loop, a worker's is read by the queue's pass.
func deadlinePasses(t *testing.T, f *endingFixture) {
	past := time.Now().Add(-time.Second)
	f.exec(`UPDATE wait_leases SET deadline_at = ? WHERE status = 'armed'`, past.UTC().Format(time.RFC3339Nano))
	if f.worker {
		return
	}
	f.loop.Waits.EnterSleep(t.Context(), endingSession, past, "wait", []loopwake.WaitTrigger{loopwake.WaitTriggerTimer}, nil, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
	testutil.WaitFor(t, "the deadline to fire", func() bool { return f.visible.Load() == 0 })
}

// waitWay is one way in which a wait can end.
type waitWay struct {
	name string
	ends func(t *testing.T, f *endingFixture, kind waitKind)
	// applies limits it to some waits; nil is all.
	applies func(kind loopwake.WaitTrigger, ofWorker bool) bool
	// silent holds if the turn that ended an ordinary wait needs no message.
	silent bool
}

func waitWays() []waitWay {
	return []waitWay{
		{name: "it happens", ends: func(t *testing.T, f *endingFixture, kind waitKind) {
			if kind.happens != nil {
				kind.happens(t, f)
			}
		}},
		{name: "its deadline passes", ends: func(t *testing.T, f *endingFixture, _ waitKind) { deadlinePasses(t, f) }},
		{name: "a turn takes over", silent: true, ends: func(t *testing.T, f *endingFixture, _ waitKind) {
			f.loop.Waits.InterruptSleep(t.Context(), endingSession)
			_ = f.openTurn(nil)
		}},
		{
			name:    "an instruction arrives",
			applies: func(_ loopwake.WaitTrigger, ofWorker bool) bool { return ofWorker },
			ends:    func(_ *testing.T, f *endingFixture, _ waitKind) { f.instruct() },
		},
		{
			// A subscription is taken up again and then answered; a command is lost.
			name: "the engine restarts",
			ends: func(t *testing.T, f *endingFixture, kind waitKind) {
				f.takeUp()
				if f.program == nil && kind.happens != nil {
					kind.happens(t, f)
				}
			},
		},
	}
}

// waitOutcome is all a session can tell about how its wait ended.
type waitOutcome struct {
	status  string
	kind    string
	outcome awaitstore.Outcome
	report  string
	job     api.WorkerStatus
	// told counts the turns and messages that carried the result.
	told  int
	stops int
}

var storedID = regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

// numberIDs replaces the identities a store gave its own records by the order
// in which they first appear: the same record keeps its number, another gets its own.
func numberIDs(report string) string {
	numbers := map[string]int{}
	return storedID.ReplaceAllStringFunc(report, func(id string) string {
		if numbers[id] == 0 {
			numbers[id] = len(numbers) + 1
		}
		return fmt.Sprintf("id-%d", numbers[id])
	})
}

func (f *endingFixture) outcome(leaseID string) waitOutcome {
	f.t.Helper()
	status, winner := f.wait(leaseID)
	report := numberIDs(winner.Report)
	got := waitOutcome{status: status, kind: winner.Kind, outcome: winner.Outcome, report: report, told: len(f.resumed) + f.opened, stops: f.stops}
	if f.worker {
		job, found, err := f.tasks.ReadTask(f.t.Context(), endingJob)
		testutil.FailErr(f.t, "read the job", err)
		if !found {
			f.t.Fatal("the job is gone")
		}
		got.job = job.Status
	}
	return got
}

// takeUp starts an engine that takes up the stored waits. One that cannot read
// them does not serve, and is started again.
func (f *endingFixture) takeUp() {
	f.t.Helper()
	for range 3 {
		if f.stop != nil {
			// Nothing of an engine outlives it, so what it started ends first.
			f.join()
			f.stop()
			f.join()
		}
		ctx, stop := context.WithCancel(f.t.Context())
		f.stop = stop
		f.visible.Store(0)
		f.start()
		f.loop.Subscriptions.SetLostProgramResult(func(ctx context.Context, _, _ string, _ json.RawMessage) (tools.ProgramReceipt, error) {
			return tools.ProgramReceipt{State: api.CommandProgramStateCompleted, Result: endingResult}, f.ask(ctx)
		})
		if f.probed {
			f.loop.Subscriptions.SetClock(hurriedClock{commandprogram.SystemClock()})
		}
		if loopwake.RecoverWaitLeases(ctx, f.loop.Subscriptions, f.waits) == nil {
			return
		}
	}
	f.t.Fatal("the engine does not take up its waits")
}

// hurriedClock repeats a probe at once.
type hurriedClock struct{ commandprogram.Clock }

func (c hurriedClock) AfterFunc(_ time.Duration, f func()) func() bool {
	return c.Clock.AfterFunc(time.Millisecond, f)
}

// heldClock never fires a timer. It tells when one was armed and whether it was stopped.
type heldClock struct {
	commandprogram.Clock
	armed   chan struct{}
	stopped atomic.Bool
}

func (c *heldClock) AfterFunc(time.Duration, func()) func() bool {
	close(c.armed)
	return func() bool { c.stopped.Store(true); return true }
}

// A closed engine probes no longer, so it cannot end a wait that the next one takes up.
func TestTheEnginesCloseJoinsItsConditionProbes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	t.Cleanup(server.Close)
	f := newEndingFixture(t, false)
	lease := f.lease(awaitstore.Condition{Kind: string(loopwake.WaitTriggerHTTPReady), URL: server.URL, Method: http.MethodGet, StatusMin: 200, StatusMax: 299})
	lease.LoopbackPorts = []uint16{uint16(server.Listener.Addr().(*net.TCPAddr).Port)}
	_, err := f.waits.Arm(t.Context(), lease)
	testutil.FailErr(t, "wait on the server", err)
	clock := &heldClock{Clock: commandprogram.SystemClock(), armed: make(chan struct{})}
	f.loop.Subscriptions.SetClock(clock)
	testutil.FailErr(t, "take up the wait", loopwake.RecoverWaitLeases(t.Context(), f.loop.Subscriptions, f.waits))
	testutil.AwaitClosed(t, "the probe waits for its next turn", clock.armed)
	f.loop.Waits.StopSleepTimers()
	f.join()
	if !clock.stopped.Load() {
		t.Fatal("the engine closed while its probe went on")
	}
}

// endWait ends a wait while the nth step of the engine fails, and returns what
// the session was told once the store answers again. With nth 0 none fails.
func endWait(t *testing.T, trigger loopwake.WaitTrigger, way waitWay, ofWorker bool, nth int) (got waitOutcome, failed bool) {
	t.Helper()
	kind := waitKinds()[trigger]
	f := newEndingFixture(t, ofWorker)
	f.probed = kind.probed
	leaseID := kind.arm(t, f)
	if f.program == nil && trigger != loopwake.WaitTriggerWatchMatch && !kind.probed {
		f.takeUp()
	}
	f.faults.ArmAny(nth)
	if kind.probed && way.name == "it happens" {
		f.takeUp()
	}
	way.ends(t, f, kind)
	_, _ = f.queue.ResumeReadyWaits(t.Context())
	if kind.probed {
		f.awaitProbe(leaseID)
	}
	f.join()
	failed = f.faults.Fired()
	f.faults.Disarm()
	if way.silent {
		testutil.FailErr(t, "open the turn", f.openTurn(nil))
	}
	// Every pass asks for what the step left open.
	for range 4 {
		f.pass()
	}
	return f.outcome(leaseID), failed
}

// awaitProbe waits for the monitor of a condition, which has its own goroutine.
func (f *endingFixture) awaitProbe(leaseID string) {
	f.t.Helper()
	testutil.WaitFor(f.t, "the probe to end the wait", func() bool {
		_, _ = f.queue.ResumeReadyWaits(f.t.Context())
		status, _ := f.wait(leaseID)
		return status != "armed"
	})
}

// However a wait ends, its session hears of it once and in the same words,
// whichever step of the store fails on the way.
func TestAWaitEndsTheSameWhicheverStepFails(t *testing.T) {
	t.Parallel()
	kinds := waitKinds()
	for _, trigger := range loopwake.WaitTriggers() {
		kind, known := kinds[trigger]
		if !known {
			t.Fatalf("no wait on %s is tested", trigger)
		}
		for _, way := range waitWays() {
			for _, ofWorker := range []bool{false, true} {
				if ofWorker && kind.chatOnly || way.applies != nil && !way.applies(trigger, ofWorker) {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/worker=%t", trigger, way.name, ofWorker), func(t *testing.T) {
					t.Parallel()
					var want waitOutcome
					eachStepFails(t, func(t *testing.T, nth int) bool {
						got, failed := endWait(t, trigger, way, ofWorker, nth)
						if nth == 0 {
							requireHeard(t, got, ofWorker, way.silent && trigger != loopwake.WaitTriggerProgramDone)
							want = got
						}
						if got != want {
							t.Errorf("the session has %+v, not %+v", got, want)
						}
						return failed
					})
				})
			}
		}
	}
}

// eachStepFails runs try with no step of the store failing, then with each in
// turn until try reports that the one asked for never came. Every try has a
// store of its own and gives it back before the next.
func eachStepFails(t *testing.T, try func(t *testing.T, nth int) (failed bool)) {
	t.Helper()
	for nth := 0; ; nth++ {
		var failed bool
		if !t.Run(fmt.Sprintf("step=%d", nth), func(t *testing.T) { failed = try(t, nth) }) && nth == 0 {
			return
		}
		if nth > 0 && !failed {
			if nth == 1 {
				t.Fatal("nothing was asked of the store")
			}
			return
		}
	}
}

// requireHeard requires that a wait which ended undisturbed was told as it must be.
func requireHeard(t *testing.T, got waitOutcome, ofWorker, silent bool) {
	t.Helper()
	switch {
	case got.status == "armed":
		t.Fatalf("the wait did not end: %+v", got)
	case got.stops > 1:
		t.Fatalf("the command was stopped %d times", got.stops)
	case silent && got.told != 0:
		t.Fatalf("a turn that took over was told of an ordinary wait: %+v", got)
	case !silent && !ofWorker && got.told != 1:
		t.Fatalf("the chat was told %d times: %+v", got.told, got)
	case ofWorker && got.status != "interrupted" && got.job != api.WorkerStatusPending:
		t.Fatalf("the worker does not go on: %+v", got)
	}
}
