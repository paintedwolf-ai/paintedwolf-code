package loopwake

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScriptedLoopParksAndDetachesOnFinishedWorkerThenEndsOnceAfterLanding(t *testing.T) {
	for _, tc := range []struct {
		name         string
		deliverFirst bool
	}{
		{name: "worker_delivers_before_program_parks", deliverFirst: true},
		{name: "worker_delivers_after_program_parks", deliverFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			completions := make(chan bgprocess.Completion, 4)
			f := programtest.New(t, programtest.Options{
				Processes: func(*db.Store) *bgprocess.Registry {
					reg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
						Complete: func(_ context.Context, c bgprocess.Completion) {
							completions <- c
						},
					})
					reg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
					t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
					return reg
				},
			})
			clock := programtest.NewManualClock()
			f.Runtime.Clock = clock

			store := &awaitstore.Store{DB: f.Database}
			loop := NewLoopEngine()
			loop.Subscriptions.SetWaitStore(store)
			t.Cleanup(func() { loop.ForgetSession(context.Background(), f.Session) })

			var workersMu sync.RWMutex
			workers := workeroutcomes.ParentReading{
				CoordinatorSessionID: f.Session,
				Known:                true,
				Generation:           1,
				Workers: []workeroutcomes.WorkerReading{{
					Key:       workeroutcomes.WorkerRoundKey{WorkerName: "writer", JobID: "job-1"},
					State:     api.WorkerStateWorking,
					JobStatus: api.WorkerStatusRunning,
				}},
			}
			var owedOpen atomic.Bool
			var promptTurns atomic.Int32
			resumed := make(chan WaitDelivery, 4)

			deps := loopDepsForTest()
			deps.GetSession = func(context.Context, string) (*api.Session, error) {
				return &api.Session{ID: f.Session, Status: api.SessionStatusIdle}, nil
			}
			deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
				workersMu.RLock()
				defer workersMu.RUnlock()
				return workers, nil
			}
			deps.OwedResults = func(context.Context, string) ([]OwedResult, error) {
				if !owedOpen.Load() {
					return nil, nil
				}
				return []OwedResult{{
					Wake: anchor.WorkerTaskFinished, Subject: "job-1", EndsWait: true, StartsTurn: true,
				}}, nil
			}
			deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) { return "", nil }
			deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
				promptTurns.Add(1)
				owedOpen.Store(false)
				return &promptresult.Result{}, nil
			}
			deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
				if err := delivery.Admitted(); err != nil {
					return nil, err
				}
				owedOpen.Store(false)
				resumed <- delivery
				return &promptresult.Result{}, nil
			}
			loop.SetDeps(deps)
			f.Runtime.Parking = ProgramParking{Subscriptions: loop.Subscriptions}
			f.Configure = func(tc *tools.ToolContext) {
				tc.Effects.Out = &tools.ToolInvocationOut{}
			}

			deliverWorker := func() {
				workersMu.Lock()
				workers = workeroutcomes.ParentReading{
					CoordinatorSessionID: f.Session,
					Known:                true,
					Generation:           2,
					Workers: []workeroutcomes.WorkerReading{{
						Key:       workeroutcomes.WorkerRoundKey{WorkerName: "writer", JobID: "job-1"},
						State:     api.WorkerStateDelivered,
						JobStatus: api.WorkerStatusComplete,
					}},
				}
				workersMu.Unlock()
				owedOpen.Store(true)
				loop.Owed.Ask(t.Context(), f.Session)
			}

			// Start coordinator turn T1 and run the exact loop with until_complete.
			endTurn := loop.Admission.BeginPromptExecution(t.Context(), f.Session)
			type callOut struct {
				raw string
				err error
			}
			callDone := make(chan callOut, 1)
			go func() {
				raw, err := f.CallArgs(t, t.Context(), map[string]any{
					"command":        "echo waiting; until [ -f index.html ]; do sleep 2; done; cat index.html",
					"until_complete": true,
				})
				callDone <- callOut{raw: raw, err: err}
			}()

			// Wait until the loop has entered sleep 2 and armed the inline wait budget.
			testutil.WaitFor(t, "loop enters sleep with inline wait budget", func() bool {
				return clock.Pending() >= 2
			})

			if tc.deliverFirst {
				deliverWorker()
			}

			// Advance past ProgramInlineWait so the command parks.
			clock.Advance(toolcontract.ProgramInlineWait)
			got := testutil.Receive(t, "command parks", callDone)
			testutil.FailErr(t, "command call", got.err)
			var parked command.ParkedProgramResult
			testutil.FailErr(t, "decode parked result", json.Unmarshal([]byte(got.raw), &parked))
			if parked.State != "parked" || parked.LeaseID == "" {
				t.Fatalf("command did not park: %s", got.raw)
			}

			// Turn T1 finishes.
			endTurn()
			loop.Turns.WaitForAsyncTurns(t.Context())

			if !tc.deliverFirst {
				if len(resumed) != 0 {
					t.Fatalf("woke before worker delivered: %d resumed", len(resumed))
				}
				deliverWorker()
				loop.Turns.WaitForAsyncTurns(t.Context())
			}

			// Exactly one resume turn opens, with the detached handle and output so far.
			delivery := testutil.Receive(t, "worker wake resume turn", resumed)
			if promptTurns.Load() != 0 || len(resumed) != 0 {
				t.Fatalf("extra turns opened: promptTurns=%d extraResumed=%d", promptTurns.Load(), len(resumed))
			}
			handle := delivery.Condition.Handle
			if handle == "" {
				t.Fatalf("detached delivery missing job handle: %+v", delivery.Condition)
			}
			text := WaitEndedText(delivery.Condition)
			for _, want := range []string{"Wait ended before program_done (running)", "Your workers are done", "`" + handle + "`", "waiting"} {
				if !strings.Contains(text, want) {
					t.Errorf("wake text missing %q:\n%s", want, text)
				}
			}

			// Landing the worker's file lets the still-running loop finish.
			testutil.FailErr(t, "land index.html", os.WriteFile(filepath.Join(f.Dir, "index.html"), []byte("<h1>landed</h1>\n"), 0o644))
			clock.Advance(2 * time.Second)

			comp := testutil.Receive(t, "detached loop finishes after landing", completions)
			if comp.Handle != handle || comp.ExitCode != 0 {
				t.Fatalf("completion = %+v, want handle=%q exit=0", comp, handle)
			}
			snap, err := f.Background.Output.ReadCommandOutput(t.Context(), f.Session, handle, 0)
			testutil.FailErr(t, "read completed output", err)
			var combined strings.Builder
			for _, ch := range snap.Output.Chunks {
				combined.WriteString(ch.Text)
			}
			if !strings.Contains(combined.String(), "<h1>landed</h1>") {
				t.Fatalf("completed loop output missing landed file content: %q", combined.String())
			}

			// Wait briefly for any stray settlement goroutine and confirm the end is told once.
			loop.Turns.WaitForAsyncTurns(t.Context())
			if len(completions) != 0 || len(resumed) != 0 || promptTurns.Load() != 0 {
				t.Fatalf("loop end told more than once: extraCompletions=%d extraResumed=%d promptTurns=%d", len(completions), len(resumed), promptTurns.Load())
			}
		})
	}
}

func TestRealHostJobWaitIsNotTouchedWhenWorkersFinish(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock

	store := &awaitstore.Store{DB: f.Database}
	loop := NewLoopEngine()
	loop.Subscriptions.SetWaitStore(store)
	t.Cleanup(func() { loop.ForgetSession(context.Background(), f.Session) })

	workers := workeroutcomes.ParentReading{
		CoordinatorSessionID: f.Session,
		Known:                true,
		Generation:           1,
		Workers: []workeroutcomes.WorkerReading{{
			Key:       workeroutcomes.WorkerRoundKey{WorkerName: "writer", JobID: "job-1"},
			State:     api.WorkerStateDelivered,
			JobStatus: api.WorkerStatusComplete,
		}},
	}
	resumed := make(chan WaitDelivery, 2)
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: f.Session, Status: api.SessionStatusIdle}, nil
	}
	deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
		return workers, nil
	}
	deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) { return "", nil }
	deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		if err := delivery.Admitted(); err != nil {
			return nil, err
		}
		resumed <- delivery
		return &promptresult.Result{}, nil
	}
	loop.SetDeps(deps)
	f.Runtime.Parking = ProgramParking{Subscriptions: loop.Subscriptions}
	f.Configure = func(tc *tools.ToolContext) {
		tc.Effects.Out = &tools.ToolInvocationOut{}
	}

	// Start a real command standing at a host `wait` on a background job.
	callDone := make(chan struct {
		raw string
		err error
	}, 1)
	go func() {
		raw, err := f.Call(t, t.Context(), "sleep 600 & wait %1")
		callDone <- struct {
			raw string
			err error
		}{raw: raw, err: err}
	}()
	testutil.WaitFor(t, "wait %1 parks on host job wait", func() bool {
		if clock.Pending() > 0 {
			clock.Advance(toolcontract.ProgramParkThreshold)
		}
		return loop.Subscriptions.parkedLeaseID(f.Session) != ""
	})
	got := testutil.Receive(t, "wait %1 call returns parked", callDone)
	testutil.FailErr(t, "wait %1 call", got.err)

	// Worker finishes: because the program stands at a host job wait, it is NOT touched.
	loop.Subscriptions.resolveOwedWait(t.Context(), f.Session, OwedResult{
		Wake: anchor.WorkerTaskFinished, Subject: "job-1", EndsWait: true, StartsTurn: true,
	})
	loop.Turns.WaitForAsyncTurns(t.Context())

	if len(resumed) != 0 {
		t.Fatalf("host job wait was woken by finished worker: %d resumed", len(resumed))
	}
	if _, armed, err := store.ForSession(t.Context(), f.Session); err != nil || !armed {
		t.Fatalf("host job wait lease armed=%v err=%v, want armed=true nil", armed, err)
	}
}
